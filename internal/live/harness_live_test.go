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
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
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

// Ports is one scenario's port set: the node's two listeners, the three input
// ports it reads media on, the three relay ports the PTS taps forward from —
// and the three contribution doors.
//
// The doors are reserved for every scenario and named by only the templates
// that declare one, which is the same bargain INPUT_MID_PORT and INPUT_LO_PORT
// are already on: reserving costs one socket per door per scenario and closes
// the window dev-58 was about, while nodeOwnedPorts below is what decides which
// of them are handed to the node.
//
// SRT is a **UDP** port and comes from the datagram pool: the SRT door is a
// UDP socket with its own encryption, not a TCP one. eRTMP and CMAF-Ingest
// are TCP and come from the stream pool.
//
// Standby and RelayStandby are a *fourth* input leg and its tap, added for the
// redundancy scenario (ING-13). It is a fourth rather than a reuse of Mid
// because the two legs of a hot/standby pair carry the same track names, and
// every ladder-shaped template already means something else by Mid: a lane that
// borrowed it would read as a two-rendition ladder to anybody looking at the
// template, which is the opposite of what it is.
type Ports struct {
	Control, Public, Hi, Mid, Lo, RelayHi, RelayMid, RelayLo int

	Standby, RelayStandby int

	SRT, RTMP, CMAFIngest int

	// Prometheus is the host port the console lane publishes its Prometheus
	// container on (dev-1513). Docker binds it, never the node, so it is in no
	// nodeOwnedPorts list: the lane yields it itself before docker run.
	Prometheus int
}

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

	// timingInvariants is node.timingInvariants in the document the node was
	// last started from, or timingInvariantsErr why it did not load: the sweep
	// requires each running channel's invariant series only of a node with it
	// on (silentInvariantChannels).
	timingInvariants    bool
	timingInvariantsErr error

	// successor is the serve --takeover a press on the console's Restart
	// started (pressRestart), a process this suite did not start, and pressed
	// the node it takes over, which stays h.node: the successor shares its
	// output, so the sweep reads both logs there. handedOver is set once the
	// pressed node exited after its successor answered; Close then stops the
	// successor and holds the pressed node to exit 0 (stopSuccessor, dev-2400).
	successor  *successorSession
	pressed    *Process
	handedOver bool

	// sender is the transport matrix's sender and its version (dev-273), and is
	// written into every report so that no verdict exists without it.
	sender string

	// adoption marks the format-adoption scenarios, whose feed is tsfeed
	// splicing one encode into another at a PAT boundary. A template flag for
	// rtp's reason — the feed command is a different program rather than a
	// different argument to the same one — and a prefix match rather than one
	// name, because the same channel is run once per carriage and only the
	// template differs.
	adoption bool

	// srtListener and srtCaller mark the two SRT scenarios, and they are two
	// flags rather than one because the direction decides which side binds and
	// therefore which side has to start first (startSRTFeed).
	//
	// srtListener is the node holding the socket: `listeners.srt` binds it and
	// ffmpeg dials in as a caller, so the **node** starts first and the enforced
	// feed-then-origin order is inverted for this one scenario — the same
	// exception coldStart already makes, for a different reason.
	//
	// srtCaller is ffmpeg holding it: the node's input dials out, so the feeder
	// starts first exactly as every UDP scenario's does, and the port named by
	// @SRT_PORT@ is bound by the feeder rather than by the node.
	srtListener, srtCaller bool

	// srtIdentity is the byte-identity scenario: one node, two channels, and
	// one ffmpeg replaying a committed capture with `-c copy` to an SRT output
	// and a UDP one. The node is a listener here too, so it starts first for
	// srtListener's reason — but its feeder is a different command, its
	// streamid names a different route, and its door carries no key, so it is
	// its own flag rather than a case inside that one.
	srtIdentity bool

	// srtStandby is a udp active with an srt standby (dev-2313): fed over udp
	// first like every udp scenario, its door's key written before the node
	// starts like srtListener's, and its standby dialled by the lane.
	srtStandby bool

	// rtmpPublish marks the scenario whose feed is ffmpeg publishing to the
	// node's own RTMP door (ING-5). It is a template flag for the reason
	// srtListener is one: the feed command is a different program with a
	// different URL, not a different argument to the same one. There is only
	// one shape of it, because an Enhanced RTMP publisher always dials — so the
	// node is always the side that binds and the feed always starts second.
	rtmpPublish bool

	// cmafIngestPost marks the scenario whose feed POSTs CMAF objects at the
	// node's own CMAF-Ingest door (ING-14). It is a template flag for
	// rtmpPublish's reason and it has rtmpPublish's shape: an encoder always
	// dials, so the node is always the side that binds and the feed always
	// starts second.
	//
	// It is the one door whose feeder this repository *ships*: test/cmafposter,
	// rather than ffmpeg, because the two-node lane (dev-159) needs one poster
	// feeding two nodes. The lane runs ffmpeg's dash muxer at the same door as
	// its second feeder (see cmafIngestFFmpegArgs), which is what makes the
	// receiver's two accepted POST shapes both measured rather than one
	// measured and one asserted.
	cmafIngestPost bool

	// hlsPull is a scenario whose inputs the node pulls (hls-pull, dev-1248): no
	// feeder and no tap, since the node fetches from an origin the scenario
	// started before it, and every port it binds is its own.
	hlsPull bool

	// redundancy is the hot/standby scenario, and it is the one shape that
	// needs *two* encoders rather than one fanned out: one feed relayed to two
	// ports returns the same PTS on both, so a switch would continue the anchor
	// already in force and open no Interval at all (ING-13, and arm one of
	// TestALostInputFillsAndComesBackWithoutOverlappingANumber). standbyFeed is
	// the second one.
	redundancy  bool
	standbyFeed *Process

	taps        map[string]*udpPTSTap
	reservation *portReservation
	nodePorts   []int
	closed      bool

	// movingCounters and allowedWarnings are what this scenario declares to the
	// teardown sweep; quiet_live_test.go owns both and the reason they are
	// per-scenario rather than global.
	movingCounters, allowedWarnings []quietDeclaration

	// timingStart is, per channel and per timing-edge series (one per track,
	// dev-768), its anchoring stage's own discards as they stood when it first
	// published a segment: what a channel starting costs, which the sweep
	// allows, where what came after is held at zero unless the scenario
	// declares it (quiet_live_test.go, dev-658). Filled by watchChannelStarts while
	// the node runs.
	timingStart   map[string]map[string]float64
	timingStartMu sync.Mutex
	// watching stops the watcher, and watched is closed once it has returned.
	watching, watched chan struct{}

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
// and its zero value is what a scenario that pins nothing gets: the video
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

	// spliceFrom and spliceTo are the two encodes the adoption feeder splices,
	// and spliceAfter is how far into the run the second takes over. They are
	// arguments rather than constants because the files are lane inputs
	// generated by a recorded command, not committed fixtures — the
	// encodes have to be long enough to carry a whole time-shift window on each
	// side of the splice, and a transport stream that long is not something to
	// commit (test/tsfeed/README.md).
	//
	// spliceFor is the feeder's own plan length, which is what ends the run: the
	// lane lets the plan elapse rather than killing the feeder, so the channel's
	// way down is the ordinary one every other lane's is.
	spliceFrom, spliceTo   string
	spliceAfter, spliceFor time.Duration

	// audio replaces the `-c:a aac -b:a 96k` every leg otherwise carries. It is
	// the whole audio half of the command, so a scenario pinning it states the
	// codec, the rate and the layout together — the three things a dac3 or dec3
	// record has to match for internal/slate to have a silence for the track
	// (dev-108's matrix), and the three that are wrong together or right together.
	audio []string

	// door names the contribution door a *generated* scenario binds — "srt",
	// "ertmp" or "cmaf-ingest", empty for UDP. The committed templates infer
	// this from their file name; the transport matrix has no file, so it says
	// so here. See newHarnessFromBody.
	door string

	// coldStart starts the node with no feed at all, which is the one thing the
	// enforced startup order (feed first, then origin) exists to prevent and the
	// one scenario shape that needs it: a channel that goes on air on slate
	// before its first packet has ever arrived (GEN-5). The feed is started
	// later, by the scenario, with startColdStartFeed.
	coldStart bool

	// lockedStandby is the video arguments the redundancy template's standby
	// leg adds after the encoder's own, and setting it puts the pair on one
	// timeline: no standbyClockOffset, so a switch continues the anchor in force
	// and is a Configuration change when these arguments change the sets. That
	// is dev-718's locked encoders whose SPS differ (dev-762). Empty is the ordinary
	// pair, two clocks and identical sets.
	lockedStandby []string

	// oneEncoder feeds the redundancy pair from one encoder over two paths
	// rather than from two encoders, so both legs carry the same bytes and the
	// same timestamps (dev-763), and standbyLead is how far the standby's path runs
	// ahead of the active's (negative: behind). See startOneEncoderPair.
	oneEncoder  bool
	standbyLead time.Duration

	// gop replaces the encoder's keyframe interval of 50 frames, two seconds
	// at the feed's 25 fps (withGOP). Zero keeps it.
	gop int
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
// the gap *did* buy was dev-58: the number goes back to the kernel's pool, another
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
// this suite's harnesses behind each other's boots. The one wait is
// reclaimUDP's: it waits out the kernel's linger on a just-closed port, see
// there for what that costs everybody else.
var portHandover sync.RWMutex

func reservePorts(t *testing.T) *portReservation {
	t.Helper()
	portHandover.Lock()
	defer portHandover.Unlock()
	r := &portReservation{tcp: make(map[int]net.Listener, 5), udp: make(map[int]*net.UDPConn, 10), sinks: map[int]chan struct{}{}}
	// Five stream ports: control, public, the two TCP contribution doors and
	// the console lane's Prometheus.
	stream := make([]int, 0, 5)
	for range 5 {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		r.tcp[port] = listener
		stream = append(stream, port)
	}
	// The hi relay first, with the port above it: it is the one port an RTCP
	// sender is aimed at (the matrix's ffmpeg arm on the udp-rtp row), and its
	// RTCP lands on the port above (rtcpport_test.go, dev-623). The neighbour is
	// held for as long as the reservation lasts and is in no field of Ports, so
	// it is handed to nobody — no node, here or in another harness, binds the
	// number a sender report arrives on.
	relayHi, rtcp, err := reserveRTPPort()
	if err != nil {
		t.Fatal(err)
	}
	for _, socket := range []*net.UDPConn{relayHi, rtcp} {
		r.udp[socket.LocalAddr().(*net.UDPAddr).Port] = socket
	}
	// Eight more datagram ports: the three ladder inputs, the other two relays,
	// the standby input and its relay (ING-13), and the SRT door.
	datagram := []int{relayHi.LocalAddr().(*net.UDPAddr).Port}
	for range 8 {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
		if err != nil {
			t.Fatal(err)
		}
		port := socket.LocalAddr().(*net.UDPAddr).Port
		r.udp[port] = socket
		datagram = append(datagram, port)
	}
	r.ports = Ports{
		Control: stream[0], Public: stream[1],
		RelayHi: datagram[0], Hi: datagram[1], Mid: datagram[2], Lo: datagram[3],
		RelayMid: datagram[4], RelayLo: datagram[5],
		Standby: datagram[6], RelayStandby: datagram[7],
		SRT: datagram[8], RTMP: stream[2], CMAFIngest: stream[3], Prometheus: stream[4],
	}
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
// number to the kernel's pool for a minute. The bind usually loses first: Darwin
// keeps a closed port bound for a few milliseconds when another process fed it,
// which is a cut leg's relay port every time (udpbind_test.go), so the bind
// retries through bindUDPPort until the linger is over. An error is what is left
// once that has waited udpPortLetGoWithin: a stranger holds the number, which
// the caller logs and restoreLeg's retry exists for. The retry runs under the
// caller's portHandover read lock, and it has to: the instant the linger ends
// the port is free, and only that lock keeps a reservation's `:0` off it. Every
// other harness pays for the wait, not only its reservations: a reservation
// queued for the write side stops new readers too, so their hand-overs wait
// behind it. The usual wait is a few milliseconds; dev-470 measured the linger at
// up to 1.25 s under a full suite's load; a stranger holding the number makes
// it udpPortLetGoWithin plus lsof's run, about seven seconds.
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
func (r *portReservation) reclaimUDP(port int) error {
	if r == nil {
		return nil
	}
	socket, err := bindUDPPort(port)
	if err != nil {
		return err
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
	return nil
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
	}{
		{"INPUT_HI_PORT", h.ports.Hi}, {"INPUT_MID_PORT", h.ports.Mid}, {"INPUT_LO_PORT", h.ports.Lo},
		// The standby leg, on the same bargain as the two ladder legs above:
		// reserved for every scenario and handed over only by the one template
		// that names it (ING-13).
		{"INPUT_STANDBY_PORT", h.ports.Standby},
		// The three contribution doors. A door is node-owned in exactly the
		// same sense an input port is — the rendered document tells the node to
		// bind it — so a template that declares one has to hand it over, and
		// one that does not must keep the reservation rather than leave the
		// number in the kernel's pool for the length of the test (dev-58).
		{"SRT_PORT", h.ports.SRT}, {"RTMP_PORT", h.ports.RTMP}, {"CMAF_INGEST_PORT", h.ports.CMAFIngest},
	} {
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
	body, err := os.ReadFile(filepath.Join("..", "..", "test", "live", template+".cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	return newHarnessFromBody(t, template, body, choice)
}

// shortTempDir is a node's segdir. The node keeps its hand-off socket at
// <segdir>/.state/handoff.sock, which under t.TempDir's path on macOS is longer
// than a Unix socket address holds, so every node with a segdir would start
// without the socket and log the WARN that says so (testsupport.ShortTempDir).
func shortTempDir(t *testing.T) string {
	t.Helper()
	return testsupport.ShortTempDir(t)
}

// newHarnessFromBody is newHarnessWith for a document this process generated
// rather than one committed under test/live.
//
// It exists for the transport matrix (matrix_test.go), which runs one scenario
// body over four transports and therefore cannot have a file per arm — and it
// is a split rather than a second constructor because everything below is what
// a generated document needs too: the port reservation and its retry, the
// token rendering, the secret files a #SecretRef is resolved from at bind, the
// taps, the enforced feed-then-origin order and the teardown sweep. `template`
// is still passed, because it names the scenario in reports and because the
// committed lanes key their shape off it; a generated arm says what it binds
// through feedChoice.door instead, since there is no file name to infer it
// from.
func newHarnessFromBody(t *testing.T, template string, body []byte, choice feedChoice) *Harness {
	t.Helper()
	requireTimingInvariants(t, template, body)
	h := &Harness{t: t, tmp: shortTempDir(t), control: &http.Client{Timeout: 2 * time.Second}, public: &http.Client{Timeout: 2 * time.Second}}
	h.choice = choice
	h.rtp = template == "rtp"
	h.adoption = strings.HasPrefix(template, "adoption")
	// The two SRT shapes, and they are separate booleans rather than one
	// because the *direction* decides which side binds and therefore which side
	// has to start first (see startSRTFeed).
	//
	// The cold-start door scenario is a listener too, and it is named here
	// rather than given a flag of its own because everything the flag decides
	// is true of it verbatim: the node binds the socket, so the passphrase file
	// has to be on disk before the node starts, no PTS tap has a leg to sit on,
	// and nothing can be dialled until the node is up. What it does *not* share
	// is the feeder, which is why it is startColdStartSRTFeed that the scenario
	// calls rather than startSRTFeed.
	h.srtListener = template == "srt"
	h.srtCaller = template == "srt-caller"
	// Enhanced RTMP has one shape and not two: a publisher always dials, so
	// the node is always the side that binds and the feed always starts after
	// it — the same order as SRT listener mode and for the same reason.
	//
	// Every scenario over this door and not only the first, on
	// h.cmafIngestPost's rule: rtmp-adoption.cue.tmpl declares the same door and
	// the same #SecretRef, and a prefix is what keeps the stream-key file
	// written and the feeder unstarted for it too.
	h.rtmpPublish = strings.HasPrefix(template, "rtmp")
	// Every cmaf-ingest scenario, not only the first: the door is the side that
	// binds, so the feed cannot be started before the node whatever the
	// scenario adds on top (the anchored one adds the deterministic anchor and
	// a declared format).
	h.cmafIngestPost = strings.HasPrefix(template, "cmaf-ingest")
	h.hlsPull = strings.HasPrefix(template, "hls-pull")
	h.srtIdentity = template == "srt-identity"
	h.srtStandby = template == "srt-standby"
	h.redundancy = template == "redundancy"
	// A generated arm names its door, because the three things the name-based
	// flags above decide are all true of it and none of them can be read off
	// "matrix": the credential file that has to be on disk before the node
	// starts, the PTS taps that have no leg to sit on behind a door, and the
	// enforced order — the node is the side that binds, so there is nothing to
	// dial until it is up.
	switch choice.door {
	case "srt":
		h.srtListener = true
	case "ertmp":
		h.rtmpPublish = true
	case "cmaf-ingest":
		h.cmafIngestPost = true
	}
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
	h.expectsWarning("this spill directory holds files open-origin did not mark as its own",
		"SEGDIR is the harness's temporary directory, and the one entry a node with a spill directory finds unmarked is the scenario.cue rendered into it")
	t.Cleanup(h.Close)
	configPath := filepath.Join(h.tmp, "scenario.cue")
	h.configPath = configPath
	for attempt := 1; attempt <= 3; attempt++ {
		h.reservation.release()
		h.reservation = reservePorts(t)
		h.ports = h.reservation.ports
		h.nodePorts = h.nodeOwnedPorts(body)
		h.controlBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Control)
		h.publicBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Public)
		replacements := map[string]string{"CONTROL_PORT": fmt.Sprint(h.ports.Control), "PUBLIC_PORT": fmt.Sprint(h.ports.Public), "INPUT_HI_PORT": fmt.Sprint(h.ports.Hi), "INPUT_MID_PORT": fmt.Sprint(h.ports.Mid), "INPUT_LO_PORT": fmt.Sprint(h.ports.Lo), "SEGDIR": strconv.Quote(h.tmp), "MULTICAST_GROUP": h.multicastGroup, "MULTICAST_INTERFACE": h.multicastInterface, "SRT_PORT": fmt.Sprint(h.ports.SRT), "RTMP_PORT": fmt.Sprint(h.ports.RTMP), "CMAF_INGEST_PORT": fmt.Sprint(h.ports.CMAFIngest), "INPUT_STANDBY_PORT": fmt.Sprint(h.ports.Standby), "PROMETHEUS_PORT": fmt.Sprint(h.ports.Prometheus)}
		rendered, renderErr := RenderTemplate(body, replacements)
		if renderErr != nil {
			t.Fatal(renderErr)
		}
		if err := os.WriteFile(configPath, rendered, 0o600); err != nil {
			t.Fatal(err)
		}
		if h.srtListener || h.srtStandby {
			// The SRT door's pre-shared key, written where the rendered
			// document points at it and before the node starts — a #SecretRef
			// is resolved once, at bind, so a file that arrived later would be
			// a startup failure rather than a late success.
			//
			// With a trailing newline **on purpose**: that is what a secret
			// mount writes, and config.ResolveSecret trims it for a file
			// reference precisely so a passphrase that differs from the peer's
			// by a "\n" cannot fail in the least diagnosable way there is.
			if err := os.WriteFile(filepath.Join(h.tmp, "srt-passphrase"),
				[]byte(srtLanePassphrase+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if h.rtmpPublish {
			// The RTMP door's stream key, on the same rule as the SRT
			// passphrase above: written where the rendered document points at
			// it and before the node starts, because a #SecretRef is resolved
			// at bind and a file that arrived later would be a startup failure
			// rather than a late success. With a trailing newline on purpose —
			// that is what a secret mount writes, and config.ResolveSecret
			// trims it for a file reference precisely so a credential off by a
			// "\n" cannot fail in the least diagnosable way there is.
			if err := os.WriteFile(filepath.Join(h.tmp, "rtmp-stream-key"),
				[]byte(rtmpLaneStreamKey+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if template != "multicast" && !h.rtp && !h.srtListener && !h.srtCaller &&
			!h.srtIdentity && !h.rtmpPublish && !h.cmafIngestPost && !h.hlsPull {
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
		// The enforced order — feed evidence first, then the origin — with its
		// two documented exceptions. A cold-start channel has no feed to take
		// evidence from. And an **SRT listener-mode** scenario cannot be fed
		// first at all: the node is the side that binds, so there is nothing to
		// dial until it is up. Its feed is started by startSRTFeed once the
		// node's own log line has named the address its door took, which is a
		// stronger readiness signal than the ~2 s an operator at a terminal
		// would give it.
		if !h.choice.coldStart && !h.srtListener && !h.srtIdentity && !h.rtmpPublish &&
			!h.cmafIngestPost && !h.hlsPull {
			h.startFeed()
			// The wait has a third exception, and it is the mirror of the
			// second: an SRT *caller*-mode scenario's feeder is the listener,
			// and a listener with no peer produces no frames at all — it is
			// blocked in accept until the node dials it. So the feeder is
			// started first, as the order requires, and its evidence is taken
			// after the node is up rather than before. What replaces the wait
			// is not nothing: the lane's own waitForLive is evidence of the
			// same fact one layer further on, and a feeder that never accepted
			// would fail it.
			if !h.srtCaller {
				h.WaitFor(feedProgressTimeout, "feed progress", func() (bool, string, error) {
					log := processText(h.feed)
					// A tsfeed feeder prints its plan's first phase rather
					// than ffmpeg's frame counter, and every scenario whose
					// feed is tsfeed has to be named here: the adoption lane
					// timed out on its full 15 s deadline with "-> clean"
					// already in its log, which is a feeder working and a
					// condition that could not see it.
					return strings.Contains(log, "frame=") ||
						(h.rtp || h.adoption) && strings.Contains(log, "-> clean"), log, nil
				})
				if !h.rtp && !h.adoption {
					h.waitForFeedCaughtUp(h.feed)
					// A redundancy lane's standby leg is a feed too: with a
					// locked standby it shares the active's timeline, and a
					// lag it drains moves that timeline the same way.
					if h.standbyFeed != nil {
						h.waitForFeedCaughtUp(h.standbyFeed)
					}
				}
			}
		}
		if h.startNode(10 * time.Second) {
			return h
		}
		log := processText(h.node)
		if !strings.Contains(log, "address already in use") || attempt == 3 {
			t.Fatalf("open-origin did not start on attempt %d\n%s", attempt, h.diagnostics("startup", nil))
		}
		stopProcess(h.node)
		stopProcess(h.feed)
		h.stopTaps()
		h.node, h.feed = nil, nil
	}
	t.Fatal("unreachable")
	return nil
}

// readrateCatchup is the rate ffmpeg's -re reads at while the input is behind
// wall time: 1.05 times the read rate unless -readrate_catchup says otherwise
// (fftools/ffmpeg_demux.c), and no feed this harness starts says otherwise.
const readrateCatchup = 1.05

// feedProgressTimeout is how long a feed started first has to show progress
// at all, and so how long its lag may still grow while its encoder starts.
const feedProgressTimeout = 15 * time.Second

// ffmpegStatsPeriod is how often ffmpeg prints a -progress block: its
// stats_period default, 500000 µs (fftools/ffmpeg_opt.c:81 in n9.0.1). A
// reading is up to one period old, so the deadline allows one more.
const ffmpegStatsPeriod = 500 * time.Millisecond

// feedRate is the frame rate the feed's own command line asks its lavfi source
// for (`testsrc2=...:rate=25`), which every ffmpeg feed this harness starts has.
var feedRate = regexp.MustCompile(`:rate=([0-9]+)(?:/([0-9]+))?`)

// waitForFeedCaughtUp holds the node back until the feed's lag behind wall
// time is within one of its frames (dev-2339). An encoder slow to start under
// contention leaves an -re feed seconds behind, and -re then reads faster than
// real time until it has caught up: a node anchored before that sees the
// feed's timestamps gain the whole lag on wall time, and a restart's kept
// anchor is then rightly refused on drift (seen: 3.8 s at the first anchor).
//
// The lag is ffmpeg's own, from its latest -progress block: speed is out_time
// over the wall time ffmpeg has run, so the lag is out_time/speed - out_time.
// The deadline is the earliest a feed can drain its worst lag at -re's catch-up
// rate (plus one stats period, the age a reading may have), counted from the
// reading that showed it. A feed that shows no reading at all within
// feedProgressTimeout fails too. The worst may move while the
// encoder starts (feedProgressTimeout); after that a lag that grows or stops
// falling meets the deadline, and the wait fails naming the lag.
func (h *Harness) waitForFeedCaughtUp(feed *Process) {
	h.t.Helper()
	args := strings.Join(feed.cmd.Args, " ")
	rate := feedRate.FindStringSubmatch(args)
	if rate == nil {
		h.t.Fatalf("no frame rate in the feed's command line to bound its lag by: %s", args)
	}
	frames, _ := strconv.ParseFloat(rate[1], 64)
	per := 1.0
	if rate[2] != "" {
		per, _ = strconv.ParseFloat(rate[2], 64)
	}
	frame := time.Duration(per / frames * float64(time.Second))
	var first, worst time.Duration
	var firstAt, worstAt, deadline time.Time
	entered := time.Now()
	for {
		lag, read := feedLag(processText(feed))
		now := time.Now()
		if read && lag <= frame {
			if deadline.IsZero() {
				h.t.Logf("%s: the feed's lag is %v, within a frame (%v), at its first reading", feed.name, lag, frame)
				return
			}
			h.t.Logf("%s: the feed's lag is %v, within a frame (%v), after %v of waiting; it was %v at its first "+
				"reading and %v at its worst, which -re drains by %v after it, and it took %v (margin %v)",
				feed.name, lag, frame, now.Sub(entered).Round(time.Millisecond), first, worst,
				deadline.Sub(worstAt).Round(time.Millisecond), now.Sub(worstAt).Round(time.Millisecond),
				deadline.Sub(now).Round(time.Millisecond))
			return
		}
		if !read && now.Sub(entered) > feedProgressTimeout {
			h.t.Fatalf("%s: no -progress block carried both out_time and speed within %v, so the feed's lag "+
				"cannot be read\n%s", feed.name, feedProgressTimeout, h.diagnostics(processText(feed), nil))
		}
		if read && (deadline.IsZero() || lag > worst && now.Sub(firstAt) < feedProgressTimeout) {
			if deadline.IsZero() {
				first, firstAt = lag, now
			}
			worst, worstAt = lag, now
			deadline = now.Add(time.Duration(float64(lag)/(readrateCatchup-1)) + ffmpegStatsPeriod)
		}
		if !deadline.IsZero() && now.After(deadline) {
			h.t.Fatalf("%s: the feed is %v behind wall time and never came within a frame (%v) of it: at -re's "+
				"catch-up rate (%.2fx) its worst lag, %v, drains by %s\n%s", feed.name, lag, frame, readrateCatchup,
				worst, deadline.Format(time.RFC3339Nano), h.diagnostics(processText(feed), nil))
		}
		select {
		case <-time.After(waitForPoll):
		case <-h.t.Context().Done():
			h.t.Fatalf("waiting for %s to catch up\n%s", feed.name, h.diagnostics(processText(feed), nil))
		}
	}
}

// feedLag is the lag behind wall time ffmpeg's latest -progress block shows:
// out_time/speed - out_time. read is false until a block carries both.
func feedLag(progress string) (lag time.Duration, read bool) {
	var out float64
	for line := range strings.Lines(progress) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		value = strings.TrimSpace(value)
		switch key {
		case "out_time_us":
			out, _ = strconv.ParseFloat(value, 64)
		case "speed":
			if speed, err := strconv.ParseFloat(strings.TrimSuffix(value, "x"), 64); err == nil && speed > 0 && out > 0 {
				lag, read = time.Duration((out/speed-out)*float64(time.Microsecond)), true
			}
		}
	}
	return lag, read
}

// startNode hands the node the ports its own configuration names and starts it.
// The release and the exec happen under the hand-over read lock and nothing
// else does: the lock is not held across the wait, because a read lock held for
// a whole startup would put every other harness's reservation behind this
// node's boot, and this suite measures things in tenths of a second. What is
// left uncovered is the child's own bind latency, which is the case the
// three-attempt retry in newHarness was written for and reports by name.
func (h *Harness) startNode(timeout time.Duration) bool {
	h.readTimingInvariants()
	func() {
		portHandover.RLock()
		defer portHandover.RUnlock()
		h.reservation.yield(h.nodePorts...)
		h.node = startProcess(h.t, "open-origin", os.Getenv("OPEN_ORIGIN_BIN"), "serve", "-config", h.configPath)
	}()
	h.watchChannelStarts()
	return h.waitForNodeStartup(timeout)
}

func (h *Harness) restartNode() {
	h.expectsDiscards("timing", "a restart ends every channel's pipeline, so what each still held goes, and "+
		"every channel starts again, dropping what its first anchor leaves behind")
	if !h.startNode(10 * time.Second) {
		h.t.Fatalf("restarted open-origin did not become ready\n%s", h.diagnostics("restart", nil))
	}
}

// takeOverNode starts serve --takeover on the running node's configuration and
// waits for it to serve and for the running node to hand over and exit
// (ADR-0017, dev-2264). The taker inherits every socket, so no port is yielded.
func (h *Harness) takeOverNode() {
	h.t.Helper()
	h.expectsTakeoverDiscards()
	running := h.node
	h.stopWatchingChannelStarts()
	h.readTimingInvariants()
	h.node = startProcess(h.t, "open-origin", os.Getenv("OPEN_ORIGIN_BIN"), "serve", "--takeover", "-config", h.configPath)
	h.watchChannelStarts()
	if !h.waitForNodeStartup(30 * time.Second) {
		h.t.Fatalf("the taking node did not serve\n%s", h.diagnostics("takeover", nil))
	}
	// The taker serves before the seal, so a refusal comes after
	// waitForNodeStartup passed: the running node runs on and the taker exits.
	// Retired first, so a failure's report holds the running node's log too.
	h.retired = append(h.retired, running)
	select {
	case <-running.done:
	case <-h.node.done:
		h.t.Fatalf("the taker exited and the running node runs on, which a refused takeover does (dev-2333)\n"+
			"running node:\n%s\ntaker:\n%s", processText(running), processText(h.node))
	case <-time.After(30 * time.Second):
		// A refusal the taker has not yet exited on is a refusal still (dev-2333).
		if log := processText(running); strings.Contains(log, "the takeover is refused") {
			h.t.Fatalf("the running node refused the takeover and runs on (dev-2333)\nrunning node:\n%s\ntaker:\n%s",
				log, processText(h.node))
		}
		h.t.Fatalf("the running node did not exit once the taker served\n%s", processText(running))
	}
	// The taker logs its answer only once the running node's 'E' acknowledged it
	// and it has written what it held since the seal (dev-2516), which can be after
	// the running node exited. That write is the seal's held packs, which the
	// running node's own seal commits within its drain timeout, and no lane's is
	// longer than the schema's.
	h.WaitFor(schemaDrainDefault, "the taker's answer to the seal on its log", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, "the running node sealed and this node answered"), tail(log), nil
	})
}

// expectsTakeoverDiscards declares what a takeover drops, whoever starts the
// taker: the harness (takeOverNode) or a press (pressRestart).
func (h *Harness) expectsTakeoverDiscards() {
	h.expectsDiscards("timing", "a takeover ends every channel's pipeline in the running node at a "+
		"boundary, and the taker starts each channel again, dropping what its first anchor leaves behind")
	h.expectsDiscards("sink", "the taker packages beside the running node from the first datagram it is "+
		"forwarded, so it packages positions the running node seals, and a position a committed pack holds "+
		"is not written twice (OUT-8, rule c)")
}

func (h *Harness) waitForNodeStartup(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		log := processText(h.node)
		if strings.Contains(log, "open-origin serving") {
			return true
		}
		if strings.Contains(log, "address already in use") {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// Every child gets a process group of its own, and stopProcess signals the
// group rather than the process. The two halves are one decision and neither
// works without the other.
//
// A child is not always the process this suite is trying to stop. `go run`
// compiles and then *execs the program as its own child*, so signalling the
// `go run` parent leaves the program running — and holding the write end of the
// stdout pipe it inherited, which is what os/exec's copying goroutine waits on,
// so `cmd.Wait()` never returns either. Measured on the CMAF-Ingest pair lane
// before it worked around this by building its poster: fourteen minutes blocked
// on `<-p.done`, and the poster still posting. Reproduced here at will: the
// child killed after the three-second grace, the grandchild alive and writing,
// stopProcess never returning (dev-183).
//
// What this costs, and it is not nothing: a child in the test binary's own
// process group is reached by a Ctrl-C at the terminal, because a terminal
// signals the whole foreground group. A child in a group of its own is not.
// armSweeps below is what puts that back.
func startProcess(t *testing.T, name, command string, args ...string) *Process {
	t.Helper()
	if command == "" {
		t.Fatalf("%s command is empty", name)
	}
	p := &Process{name: name, done: make(chan struct{})}
	p.cmd = exec.Command(command, args...)
	p.cmd.Stdout, p.cmd.Stderr = lockedWriter{p}, lockedWriter{p}
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", name, err)
	}
	trackProcess(t, p)
	go func() {
		err := p.cmd.Wait()
		p.mu.Lock()
		p.exit = err
		p.mu.Unlock()
		// Untracked where it is reaped, not where it is stopped: a process that
		// exits on its own frees its PID, and a sweep or the watchdog must
		// never signal whatever group later takes that number (dev-2155).
		startedProcesses.Lock()
		if _, ok := startedProcesses.open[p]; ok {
			delete(startedProcesses.open, p)
			tellWatchdog('-', p)
		}
		startedProcesses.Unlock()
		close(p.done)
	}()
	return p
}

// startedProcesses is every process this suite has started and not yet reaped,
// and it exists for the cases a t.Cleanup cannot cover: the run ended by hand,
// by its deadline, or by its parent's death. Once swept, the run is over, and a
// process started after that is stopped as it starts.
var startedProcesses struct {
	sync.Mutex
	open     map[*Process]struct{}
	swept    bool
	once     sync.Once
	watchdog *os.File
}

func trackProcess(t *testing.T, p *Process) {
	startedProcesses.Lock()
	defer startedProcesses.Unlock()
	if startedProcesses.swept {
		signalGroup(p, syscall.SIGKILL)
		return
	}
	if startedProcesses.open == nil {
		startedProcesses.open = map[*Process]struct{}{}
	}
	startedProcesses.once.Do(func() { armSweeps(t) })
	startedProcesses.open[p] = struct{}{}
	tellWatchdog('+', p)
}

// watchdogScript stops, once its stdin ends, every group it was told of and
// not told was stopped. Its stdin is a pipe whose only write end this test
// binary holds, so it ends however the binary does: a SIGKILL of it or of its
// make's whole group, or a panic, none of which runs a line of the binary's
// own code (dev-2155). Its first argument is its grace, sweepGrace. It ignores
// SIGPIPE so a closed stderr cannot stop it before its kills.
const watchdogScript = `trap '' PIPE
groups=
while read -r op pid; do
	case $op in
	+) groups="$groups $pid" ;;
	-) kept=; for g in $groups; do [ "$g" = "$pid" ] || kept="$kept $g"; done; groups=$kept ;;
	esac
done
alive=; n=0
for g in $groups; do kill -s 0 -- "-$g" 2>/dev/null && { alive="$alive $g"; n=$((n + 1)); }; done
[ "$n" -gt 0 ] || exit 0
echo "live: test binary ended — stopping $n process group(s) this suite had started" >&2
for g in $alive; do kill -s INT -- "-$g" 2>/dev/null; done
sleep "$1"
for g in $alive; do kill -s KILL -- "-$g" 2>/dev/null; done
echo "live: test binary ended — stopped $n process group(s) this suite had started" >&2
`

// startWatchdog starts the one process that outlives this binary on purpose,
// and only until it has stopped what the binary left. A group of its own keeps
// a kill of the binary's group from reaching it. A failure to start it fails
// the test but does not stop it, so the process is still tracked and the
// sweeps below are still armed.
func startWatchdog(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Errorf("watchdog pipe: %v", err)
		return
	}
	defer r.Close()
	cmd := exec.Command("sh", "-c", watchdogScript, "watchdog", fmt.Sprint(sweepGrace.Seconds()))
	cmd.Stdin, cmd.Stderr = r, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = w.Close()
		t.Errorf("starting the feeder watchdog: %v", err)
		return
	}
	startedProcesses.watchdog = w
	go func() { _ = cmd.Wait() }()
}

// tellWatchdog adds or removes a group; the caller holds startedProcesses.
func tellWatchdog(op byte, p *Process) {
	if startedProcesses.watchdog != nil {
		_, _ = fmt.Fprintf(startedProcesses.watchdog, "%c %d\n", op, p.cmd.Process.Pid)
	}
}

// sweepGrace is how long a sweep waits between its SIGINT and its SIGKILL.
const sweepGrace = 2 * time.Second

// armSweeps restores what Setpgid took away: a run that ends early leaves
// nothing behind, however it ends (dev-1940).
//
// Before the groups above, a Ctrl-C reached every ffmpeg, tsfeed, legrelay and
// poster the scenarios had started, because they shared the test binary's
// process group and a terminal signals the group. They no longer do, so the
// signal is caught here and passed on to each group this suite still owns,
// before dying the way an unhandled one would have.
//
// Three other ends run no t.Cleanup and are swept here too. go test's deadline
// panics the binary, so the sweep runs ahead of it by its own grace and as much
// again for the kills to land. A killed cmd/go reparents the binary and may
// close its stdout: the parent is watched, and SIGPIPE is caught so that a write
// to the closed stdout fails rather than killing the binary before the watch
// sees the parent go (caught, not ignored, because an ignored signal stays
// ignored in every child started after it). A killed make leaves cmd/go running
// to one of the ends above. What no code in this binary can cover, a SIGKILL of
// it or a panic, the watchdog started first covers from outside (dev-2155).
func armSweeps(t *testing.T) {
	startWatchdog(t)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	go func() { exitSwept((<-signals).String()) }()
	parent := os.Getppid()
	go func() {
		// A second is nothing beside what a feeder left running costs, and
		// the poll is one system call.
		for range time.Tick(time.Second) {
			if os.Getppid() != parent {
				exitSwept("parent exited")
			}
		}
	}()
	if deadline, ok := t.Deadline(); ok {
		time.AfterFunc(time.Until(deadline)-2*sweepGrace, func() { sweep("deadline") })
	}
}

func exitSwept(reason string) {
	sweep(reason)
	os.Exit(1)
}

// sweep stops every group this suite still owns: the signal first and the kill
// after it, which is what the terminal used to do. A node reached by SIGINT
// drains and seals its packs, and an ffmpeg reached by it closes its output.
// The grace is short because the run is over either way, and nothing here
// waits on the answer — what this owes the next run is an empty machine, since
// orphaned feeders are the next run's contended encoder. A line goes out before
// the signal as well as after the kill, so a lane that fails on a feeder the
// sweep stopped comes after its cause in the log.
func sweep(reason string) {
	startedProcesses.Lock()
	startedProcesses.swept = true
	open := make([]*Process, 0, len(startedProcesses.open))
	for p := range startedProcesses.open {
		open = append(open, p)
	}
	startedProcesses.Unlock()
	fmt.Fprintf(os.Stderr, "live: %s — stopping %d process group(s) this suite had started\n", reason, len(open))
	for _, p := range open {
		signalGroup(p, syscall.SIGINT)
	}
	time.Sleep(sweepGrace)
	for _, p := range open {
		signalGroup(p, syscall.SIGKILL)
	}
	fmt.Fprintf(os.Stderr, "live: %s — stopped %d process group(s) this suite had started\n", reason, len(open))
}

// signalGroup sends one signal to a process's whole group, which is the process
// and everything it started. A group with nothing left in it is not an error:
// the leader may already have gone. Nothing is signalled once the leader has
// been reaped, because its number is then free for the kernel to hand to
// another process (AGENTS.md rule 6), and every caller gets that here.
func signalGroup(p *Process, sig syscall.Signal) {
	if p == nil || p.cmd == nil || p.cmd.Process == nil || p.hasExited() {
		return
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, sig)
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
		if h.choice.gop != 0 {
			h.encoder = withGOP(h.encoder, h.choice.gop)
		}
	})
	return h.encoder
}

func (h *Harness) startFeed() {
	if h.rtp {
		// The RTP feed drops a packet every 503 and reorders every 11 on purpose,
		// which is the lane's subject; a dropped unit is that loss arriving.
		h.expectsDiscards("ingest-demux",
			"the RTP feed is started with --rtp-loss-every 503, so the loss it injects is what this lane measures")
		h.feed = startProcess(h.t, "tsfeed RTP", "python3", filepath.Join("..", "..", "test", "tsfeed", "tsfeed.py"),
			"--file", filepath.Join("..", "channel", "testdata", "capture.ts"), "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
			"--transport", "rtp", "--rtp-loss-every", "503", "--rtp-reorder-every", "11", "--plan", "clean:300", "--loop")
		return
	}
	if h.adoption {
		// The lane's subject: the same source, re-encoded at a second bitrate,
		// taking over mid-stream at a PAT boundary with nothing rewritten. Not
		// --loop: looping restarts the timestamps, and a lane whose only permitted timeline break is the one
		// it injects cannot have another one every few seconds.
		h.feed = startProcess(h.t, "tsfeed adoption", "python3",
			filepath.Join("..", "..", "test", "tsfeed", "tsfeed.py"),
			"--file", h.choice.spliceFrom,
			"--splice", h.choice.spliceTo,
			"--splice-after", strconv.FormatFloat(h.choice.spliceAfter.Seconds(), 'f', -1, 64),
			"--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
			"--plan", fmt.Sprintf("clean:%d", int(h.choice.spliceFor.Seconds())))
		return
	}
	if h.srtCaller {
		// The node dials out, so ffmpeg is the listener and starts first — the
		// ordinary order. The two gotchas are enforced here and not noted in a
		// comment: `-f mpegts` is explicit on the listening side, because
		// ffmpeg cannot infer a container for an output it has not connected
		// yet, and `listen_timeout` is set, because an SRT listener with no
		// peer waits forever and a lane that hung would report a timeout
		// against whatever it was waiting for next.
		// The feeder is the child that binds @SRT_PORT@ in this direction, so
		// it is handed the number the same way startNode is handed the node's:
		// under the hand-over read lock, a few instructions before exec, so it
		// is never a number the kernel could give to somebody else. nodeOwnedPorts
		// lists the placeholder for both templates because its real question is
		// "which child binds this", and yield is idempotent.
		func() {
			portHandover.RLock()
			defer portHandover.RUnlock()
			h.reservation.yield(h.ports.SRT)
			h.feed = startProcess(h.t, "ffmpeg srt-listener", "ffmpeg", h.srtFeedArgs(
				fmt.Sprintf("srt://127.0.0.1:%d?mode=listener&latency=120000&listen_timeout=30000000",
					h.ports.SRT))...)
		}()
		return
	}
	if h.redundancy {
		h.startRedundantFeeds()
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

// startRedundantFeeds starts the two independent encoders a hot/standby pair
// needs, one per leg.
//
// Two processes and not one with two outputs, and the whole redundancy lane
// rests on it. One feed relayed to two ports returns the same PTS on both, so
// the standby's first unit would land exactly where the anchor in force already
// maps it: TIME-8 would have nothing to re-anchor, no Interval would open, and
// a lane asserting forty of them would fail for a channel behaving correctly.
// Two encoders are two clocks, which is what makes a switch a genuine
// re-anchor — and it is also the deployment an operator actually builds, since
// a relayed single feed is a redundant *network path* and not a redundant
// encoder.
//
// The argument test/tsfeed/legrelay.py makes against several encoders does not
// apply here, and the reason is the pairing rule. That argument is about one
// *ladder* fed by several encoders: three IDR phases, and a channel entitled to
// refuse to start. These two encoders feed one rendition each, on two legs that
// are never live at the same time, so there is no cross-leg IDR phase to line
// up — only each leg's own -g against the grid, which is the same relation
// every other template's single encoder is on.
//
// The two differ audibly and not visually: the same 640x360 video at the same
// -g, and a 1 kHz sine against a 440 Hz one. The video has to match because the
// two legs carry one track name and a switch that changed the coded size would
// be a Configuration change rather than a re-anchor; the audio differs so that
// a human watching the lane's output can hear which leg is live.
//
// # The standby's clock is offset deliberately, and the size of the offset is
// bounded on both sides
//
// Two ffmpeg processes started a moment apart are two clocks, but only by the
// difference between two exec calls — tens of milliseconds — and that is not
// enough for anything downstream to notice. A unit is only *held* against the
// anchor in force when it is beyond the classification policy's DriftTolerance,
// which is half a segment (internal/channel's classificationPolicy), so a
// standby whose clock differed by 50 ms would be placed under the anchor already
// in force, no run would be held, no boundary would be classified, and a lane
// asserting one Interval per switch would fail for a channel behaving exactly as
// designed.
//
// So the standby's output timestamps are offset by ten seconds, and the number
// is bounded on both sides by thresholds this tree already states. It has to
// clear `SegmentDuration + DriftTolerance` — three seconds on this grid — which
// is the *second* of anomalous's two conditions and the one that decides whether
// the anchor in force still places the unit where its arrival says it belongs;
// a first attempt at four seconds cleared it by one second and produced three
// re-anchors in forty switches rather than forty. And it has to stay under
// MaxLead (30 s) and the plausibility clamp (60 s), which are what drop a unit
// whose timestamp cannot be reconciled with its arrival at all. Ten seconds
// sits with a factor of three either side.
//
// The offset is signed in one direction and both directions are exercised: the
// switch away sees the standby's clock ten seconds ahead of the anchor in force
// and the return sees the active's ten seconds behind the one that replaced it.
//
// A scenario with feedChoice.lockedStandby runs the pair on one timeline instead
// and gives the standby its own sets; see that field.
func (h *Harness) startRedundantFeeds() {
	if h.choice.oneEncoder {
		h.feed = h.startOneEncoderPair()
		return
	}
	feed := func(name string, port int, tone string, standby bool, offset time.Duration) *Process {
		args := []string{
			"-hide_banner", "-loglevel", "error", "-re",
			"-f", "lavfi", "-i", redundantLegPicture,
			"-f", "lavfi", "-i", "sine=frequency=" + tone + ":sample_rate=48000",
			"-map", "0:v", "-map", "1:a",
		}
		args = append(args, h.redundantLegEncoder(standby)...)
		args = append(args, "-c:a", "aac", "-b:a", "96k")
		if offset > 0 {
			args = append(args, "-output_ts_offset", strconv.FormatFloat(offset.Seconds(), 'f', -1, 64))
		}
		args = append(args, "-f", "mpegts",
			fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", port),
			"-progress", "pipe:1", "-nostats")
		return startProcess(h.t, name, "ffmpeg", args...)
	}
	// The active first, because it is h.feed and the startup order's feed-
	// evidence wait reads it.
	h.feed = feed("ffmpeg active", h.ports.RelayHi, "1000", false, 0)
	offset := standbyClockOffset
	if len(h.choice.lockedStandby) > 0 {
		offset = 0
	}
	h.standbyFeed = feed("ffmpeg standby", h.ports.RelayStandby, "440", true, offset)
}

// redundantLegPicture is both redundancy legs' video source.
const redundantLegPicture = "testsrc2=size=640x360:rate=25"

// redundantLegEncoder is one redundancy leg's video encode: the harness's
// encoder, and on the standby the scenario's lockedStandby after it. A lane
// that needs a leg's sets encodes a frame with exactly these arguments.
func (h *Harness) redundantLegEncoder(standby bool) []string {
	args := slices.Clone(h.videoEncoder())
	if standby {
		args = append(args, h.choice.lockedStandby...)
	}
	return args
}

// standbyClockOffset is how far the standby encoder's timestamps are shifted
// from the active's. See startRedundantFeeds for both bounds it sits between.
const standbyClockOffset = 10 * time.Second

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

// feedRestartedOnItsSession is the reason a lane that stops its feed and
// starts it again on the same UDP session declares ingest-demux: the new
// encoder starts every counter at zero, so the frame each track still held from
// the old run is dropped and counted, whatever the pause (dev-2279, dev-2286).
const feedRestartedOnItsSession = "the restarted encoder starts every counter again on the same session, and the " +
	"frame each track still held from the old run is dropped: by the counter jump when it is back within a second " +
	"(dev-2279), by the arrival gap when it is not (dev-2286)"

func (h *Harness) restartFeed() {
	h.expectsTruncationDiscards(anyAmount, "the restarted feed's first IDR can land inside the position the old run left open")
	// At most one unit per track, and a video PES with no length is held until
	// the next one starts, so nearly always one.
	h.expectsDiscards("ingest-demux", feedRestartedOnItsSession)
	h.startFeed()
	h.WaitFor(15*time.Second, "restarted ffmpeg frame progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
}

// srtFeedArgs is the one ffmpeg command both SRT directions use, differing only
// in the URL.
//
// One 720p video and one AAC audio track into one transport stream, which is
// what a listener-mode SRT input receives: the streamid routes a whole SPTS to
// one input, so there is no ladder to split across three legs the way a UDP
// scenario does.
//
// `pkt_size=1316` is the payload every other feeder in this file uses and it
// matters more here than there: 1316 is seven 188-byte transport packets, which
// is the payload internal/ingest's packets() takes unchanged and the number the
// byte-identity measurement depends on. A different size would still work and
// would stop the two replays being the same bytes in the same datagrams.
func (h *Harness) srtFeedArgs(url string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
	args = append(args, h.videoEncoder()...)
	// -f mpegts before the output URL, always and on both sides. On the
	// listening side it is the gotcha: ffmpeg cannot infer a container from an
	// srt:// output it has not connected yet, and without it the run dies with
	// "Unable to find a suitable output format".
	return append(args, "-c:a", "aac", "-b:a", "96k", "-f", "mpegts",
		url+"&pkt_size=1316", "-progress", "pipe:1", "-nostats")
}

// startSRTFeed starts the listener-mode scenario's feeder: ffmpeg as an SRT
// **caller** dialling the door the node has just bound, with the streamid that
// routes it to the channel's one input.
//
// Both of the smoke-test gotchas are enforced in code rather than noted. The
// listening side starts first and is given time to bind — and the wait is an
// observation and not the ~2 s a person would allow, because the node logs the
// address its door actually took and that line is proof the socket exists. The
// caller's own connect timeout is left at gosrt's 3 s, so a dial that loses the
// race retries inside the deadline below rather than failing the lane.
//
// It returns the instant the feeder first reported progress, which is the near
// end of every interval this lane measures.
// rtmpLaneStreamKey is the stream key the RTMP lane publishes with. It is a
// literal here and a file reference in the template, because a committed
// document must not carry a credential (OPS-5) — the harness writes it where
// the document points.
const rtmpLaneStreamKey = "open-origin-rtmp-lane-stream-key"

// rtmpLaneApp is the application half of the routing pair, and it is not a
// secret: it is what the template declares and what ffmpeg puts in the URL.
const rtmpLaneApp = "ladder"

// startRTMPFeed publishes to the node's own RTMP door once the node has said
// which address it took.
//
// The wait is on the node's log line rather than on a sleep, for startSRTFeed's
// reason: the node is the side that binds here, so there is nothing to publish
// to until it is up, and its own line is a stronger readiness signal than the
// two seconds an operator at a terminal would give it.
func (h *Harness) startRTMPFeed() time.Time {
	return h.startRTMPFeedAt(rtmpLaneRate)
}

// startRTMPFeedAt is startRTMPFeed with the publisher's frame rate named, as
// ffmpeg spells one — "25" or "30000/1001".
//
// Every lane over this door publishes rtmpLaneRate through it. The 29.97 fps
// rate lock (ratelock_live_test.go) starts its own publish instead, since its
// GOP has to be d at its own rate and rtmpFeedArgs' -g 50 is not (dev-1674).
func (h *Harness) startRTMPFeedAt(rate string) time.Time {
	h.t.Helper()

	h.WaitFor(15*time.Second, "the node's rtmp door to name the address it bound", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, fmt.Sprintf("rtmp=127.0.0.1:%d", h.ports.RTMP)), log, nil
	})

	h.feed = startProcess(h.t, "ffmpeg rtmp-publish", "ffmpeg",
		h.rtmpFeedArgs(h.videoEncoder(), h.rtmpURL(), rate)...)
	h.WaitFor(30*time.Second, "rtmp feed progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
	return time.Now()
}

// cmafIngestLanePath is the publishing point the template declares, and it is
// what both of the lane's feeders append a track to.
const cmafIngestLanePath = "/live/ladder"

// startCMAFIngestFeed starts test/cmafposter against the node's own
// CMAF-Ingest door once the node has said which address it took.
//
// The wait is on the node's log line rather than on a sleep, for startRTMPFeed's
// reason: the node is the side that binds here, so there is nothing to POST to
// until it is up, and its own line is a stronger readiness signal than the two
// seconds an operator at a terminal would give it.
//
// `go run` and not a built binary, because the poster is one of this
// repository's own programs and `go run` uses the build cache the suite has
// already warmed — a lane that built its feeder into a temporary file would add
// a path to clean up and a failure mode ("the binary is stale") the cache does
// not have.
//
// The readiness evidence is the poster's own line rather than "frame=": it is
// not ffmpeg. It prints the track count and the shape it is posting before the
// first request, which is the same class of evidence — the feeder has read its
// fixture and is about to deliver.
func (h *Harness) startCMAFIngestFeed(extra ...string) time.Time {
	h.t.Helper()

	h.WaitFor(15*time.Second, "the node's cmafIngest door to name the address it bound",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, fmt.Sprintf("cmafIngest=127.0.0.1:%d", h.ports.CMAFIngest)),
				log, nil
		})

	args := append([]string{"run", filepath.Join("..", "..", "test", "cmafposter"),
		"-url", h.cmafIngestURL(),
		"-fixture", filepath.Join("..", "..", "test", "cmafposter", "testdata")}, extra...)
	h.feed = startProcess(h.t, "cmafposter", "go", args...)
	h.WaitFor(30*time.Second, "the poster to read its fixture and start posting",
		func() (bool, string, error) {
			log := processText(h.feed)
			return strings.Contains(log, "tracks from"), log, nil
		})
	return time.Now()
}

// cmafIngestURL is the publishing point, with no track path: Interface 1 appends
// the track and the object, which is what makes the receiver's match a prefix
// match.
func (h *Harness) cmafIngestURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", h.ports.CMAFIngest, cmafIngestLanePath)
}

// cmafIngestFFmpegArgs is the lane's second feeder: ffmpeg's dash muxer posting
// per-fragment to the same door.
//
// This is §6.2 item 3's shape — one CMAF segment per request — and the four
// flags that make it one are `-method POST` (post rather than write files),
// `-streaming 1` and `-http_persistent 1` (deliver as it is produced, on one
// connection, §5.2 item 19), and the two segment-name templates that put the
// track first in the path so the receiver routes on it.
//
// Two flags are needed for a reason that is not about ingest at all: `-tag:v
// avc1` and `-tag:a mp4a` are absent here because the source is lavfi rather
// than the transport-stream capture, so the codec tags the mp4 muxer refuses
// never arise. `-g 50` is two seconds at 25 fps, so a key frame lands on every
// segment boundary the template declares.
func (h *Harness) cmafIngestFFmpegArgs(encoder []string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
	args = append(args, encoder...)
	return append(args, "-g", "50", "-c:a", "aac", "-b:a", "96k",
		"-f", "dash", "-seg_duration", "2", "-use_template", "1", "-use_timeline", "0",
		"-method", "POST", "-streaming", "1", "-http_persistent", "1",
		"-init_seg_name", "stream$RepresentationID$/init.cmf",
		"-media_seg_name", "stream$RepresentationID$/$Number%04d$.cmf",
		h.cmafIngestURL()+"/manifest.mpd", "-progress", "pipe:1", "-nostats")
}

// rtmpURL is the publish URL: the app and then the stream key, which is exactly
// the path the door splits into a routing pair.
func (h *Harness) rtmpURL() string {
	return fmt.Sprintf("rtmp://127.0.0.1:%d/%s/%s", h.ports.RTMP, rtmpLaneApp, rtmpLaneStreamKey)
}

// rtmpLaneRate is the frame rate every lane over this door publishes but one,
// as ffmpeg spells one.
//
// **25 and not 29.97, and that is the transport's arithmetic rather than a
// preference.** Enhanced RTMP counts in milliseconds, so a 25 fps publisher
// steps exactly 40 ms a frame and 1000/40 locks 25/1 on the exact path. A
// 30000/1001 publisher's steps alternate 33 and 34 ms, and — this is the part
// that was stated the wrong way round here until dev-164 measured it — *two of them
// do agree*: the real quantised sequence `round(k·1001/30)` steps 33, 34, 33,
// 33, 34, so the second step of the run is preceded by an equal one. Under the
// old rule, which locked on two agreeing steps whatever rate they named, that
// put the channel on 1000/33 ≈ 30.303 fps immediately and silently. The rate is
// reachable now, by the fit rather than by the exact path (dev-160), and
// ratelock_live_test.go is where it is asserted. A lane that published 29.97
// *here* would be measuring the fit rather than the door.
const rtmpLaneRate = "25"

// rtmpFeedArgs is one ffmpeg publish over plain rtmp.
//
// The encoder is a parameter rather than h.videoEncoder(), so the refusal lane
// can pass libsvtav1 without the harness's own choice getting in the way; the
// rate is a parameter for the lane rtmpLaneRate names.
func (h *Harness) rtmpFeedArgs(encoder []string, url, rate string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=" + rate,
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
	args = append(args, encoder...)
	// -g 50 is two seconds at 25 fps, so a key frame lands on every segment
	// boundary the template declares. At 30000/1001 it is 1.668 s, which does
	// not divide a 2.002 s grid, and the channel fails at its GOP lock (TIME-9,
	// dev-1674), so a lane at that rate sets its own GOP (withGOP). -f flv before the
	// output URL, because rtmp:// is the one container ffmpeg will not infer
	// from a scheme.
	return append(args, "-g", "50", "-c:a", "aac", "-b:a", "96k", "-f", "flv",
		url, "-progress", "pipe:1", "-nostats")
}

func (h *Harness) startSRTFeed() time.Time {
	h.t.Helper()

	h.WaitFor(15*time.Second, "the node's srt door to name the address it bound", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, fmt.Sprintf("srt=127.0.0.1:%d", h.ports.SRT)), log, nil
	})

	h.feed = startProcess(h.t, "ffmpeg srt-caller", "ffmpeg", h.srtFeedArgs(
		fmt.Sprintf("srt://127.0.0.1:%d?mode=caller&latency=120000&streamid=%s&passphrase=%s",
			h.ports.SRT, srtLaneStreamID, srtLanePassphrase))...)
	h.WaitFor(20*time.Second, "srt feed progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
	return time.Now()
}

// srtLaneStreamID is the route test/live/srt.cue.tmpl declares, and the exact
// string the feeder presents: internal/ingest parses it into (channel, input)
// and matches it exactly, so a near miss reaches no input at all.
const srtLaneStreamID = "ladder/hi"

// startSRTIdentityFeed starts the one feeder the byte-identity measurement has:
// a single ffmpeg replaying the committed capture with `-c copy` to two
// outputs, one SRT and one UDP.
//
// One process and two outputs is the whole design. The two channels then receive
// the same bytes at the same instant, so both anchor from the arrival of the
// same IDR and their segments are comparable at the same {track, number} — which
// is what "as bytes over the same positions" asks for, and what two runs of two
// templates could not give without an alignment nobody should have to trust
// (ADR-0002: every anchor in this build is arrival-time).
//
// `-c copy` and not an encode. A feeder that re-encoded would produce different
// bytes on every run and different bytes on each of its two outputs, and the
// measurement would be of the encoder rather than of the transport.
//
// The UDP port is yielded before exec for the reason the caller lane's is: in
// this scenario the *node* binds it, so it is yielded by startNode — and the
// SRT door's port likewise. Nothing here binds anything, so nothing here
// yields.
func (h *Harness) startSRTIdentityFeed() {
	h.t.Helper()

	h.WaitFor(15*time.Second, "the node's srt door to name the address it bound", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, fmt.Sprintf("srt=127.0.0.1:%d", h.ports.SRT)), log, nil
	})

	h.feed = startProcess(h.t, "ffmpeg srt+udp replay", "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-re", "-stream_loop", "-1",
		"-i", loopableCapture(h.t, h.t.TempDir()),
		"-map", "0", "-c", "copy", "-f", "mpegts",
		fmt.Sprintf("srt://127.0.0.1:%d?mode=caller&latency=120000&streamid=%s&pkt_size=1316",
			h.ports.SRT, srtIdentityStreamID),
		"-map", "0", "-c", "copy", "-f", "mpegts",
		fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", h.ports.Hi),
		"-progress", "pipe:1", "-nostats")
	h.WaitFor(20*time.Second, "the replay feed's progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
}

// srtIdentityStreamID is the route test/live/srt-identity.cue.tmpl's SRT channel
// declares. It is "srt/hi" and not "ladder/hi" because the route is the
// channel's name and the input's, and that template's channels are named after
// their transports.
const srtIdentityStreamID = "srt/hi"

// srtLanePassphrase is the door's pre-shared key: the value the harness writes
// into the file the rendered document points at, and the one the feeder
// presents. It is the string the teardown sweep greps every node log line for
// (OPS-5), so it has to be distinctive enough that a coincidence is not
// mistaken for a leak — and at least ten bytes, which is the protocol's own
// minimum.
const srtLanePassphrase = "open-origin-srt-lane-passphrase"

// cutSRTFeed is the connection-oriented cutLeg: an SRT leg is cut by killing
// the feeder, because there is no relay socket to close — the node holds the
// only socket and the peer is what goes away.
//
// The existing UDP relay path is untouched, and the two quiet-sweep
// declarations cutLeg makes are **re-derived here rather than copied**, which is
// the point of not reusing it:
//
//   - `open_origin_dropped_units_total` is declared, for cutLeg's own reason and
//     with it confirmed for this shape: the cut lands wherever the stream
//     happens to be, so the last message the node read can be half a PES
//     packet. SRT does not change that — the cut is on a message boundary, but
//     a message boundary is not a PES boundary — and the demuxer drops that
//     unit and says so once per branch.
//   - The "could not be demuxed" warning is declared for the same reason and
//     from the same cause.
//
// What is *not* carried over is any expectation about the reorder window: cutLeg
// says "the two counters dev-79 was about are untouched", and on SRT there is no
// window at all to be untouched, so the sentence would be true and meaningless.
func (h *Harness) cutSRTFeed() time.Time {
	h.t.Helper()

	h.expectsDiscards("ingest-demux",
		"killing the SRT feeder can leave the demux half a PES packet: an SRT message boundary is not a PES one")
	h.expectsTruncationDiscards(anyAmount, "the feeder is killed wherever the stream is, so a position can be left with a hole")
	h.expectsWarning("a transport packet on this input could not be demuxed",
		"the same half a PES packet, announced once per branch")
	// The third declaration is the one cutLeg does **not** make, and it is the
	// whole difference between a connectionless transport and this one: on UDP
	// the socket stays bound and silent when the sender goes away, no read
	// fails, and nothing is logged at all. Here the read fails, the branch
	// reports SourceLost and says so once per rebind — which is exactly the
	// event the fill decision is made on, so a lane that suppressed the line
	// would be hiding its own subject.
	h.expectsWarning("the input went away; rebinding",
		"a killed SRT peer closes the connection, so the read fails and the branch reports the loss: "+
			"this is the signal the disconnect measurement is about")

	// The instant is taken before the signal and not after, so every interval
	// measured from it is at least as long as the real one: a margin computed
	// from a later instant would be a margin this lane had flattered.
	at := time.Now()
	h.stopFeed()
	return at
}

// restoreSRTFeed is the connection-oriented restoreLeg: an SRT leg comes back
// by starting a new feeder, because the peer is what went away.
//
// There is no port to reclaim and no socket to adopt, which is the whole
// difference from restoreLeg and the reason that function's retry loop has no
// counterpart here. The node's door never stopped listening — it is node-level
// and outlives every channel — and the branch's route stays registered for the
// branch's lifetime rather than per session, so a reconnecting encoder is not
// refused as a stopped channel for the second it takes the branch to come back
// round its redial loop. Dialling is therefore the whole of the restore, and a
// dial that fails is a real failure rather than a lost race.
//
// It returns the instant the new feeder reported progress, which is the near
// end of a recovery interval measured from here.
func (h *Harness) restoreSRTFeed() time.Time {
	h.t.Helper()
	return h.startSRTFeed()
}

// startColdStartFeed starts the single leg a cold-start template names, at the
// size and rate the declaration states, and returns the instant ffmpeg first
// reported progress.
//
// It is a second feed shape rather than a size argument to the first because a
// cold-start channel is a different topology: one input carrying one video and
// one audio track, declared before it exists, against three legs of a ladder
// whose tracks are discovered. The size and the rate are arguments and not
// constants for the reason dev-77 was filed — a declaration that contradicts its
// own feed opens a Configuration boundary nobody expected — so the caller passes
// what its template declares and the two cannot drift apart in one file without
// drifting apart in the other.
//
// The encoder flag set is the lane's own (encoder_test.go), not the `-preset
// medium` of the recipe in the verification record under dev-107. That recipe was a
// person at a terminal watching one node; this runs beside three other harnesses
// under -parallel, where a medium-preset 720p HEVC encode does not keep up with
// `-re` and the feed becomes the subject. What matters is preserved and is
// asserted rather than assumed: `weightp=1`, so the channel that adopts these
// parameter sets is filled against weighted prediction, as a default x265
// encode's would be (dev-111).
func (h *Harness) startColdStartFeed(size string, rate int) time.Time {
	h.t.Helper()
	h.feed = startProcess(h.t, "ffmpeg cold-start", "ffmpeg",
		h.coldStartFeedArgs(size, rate,
			fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", h.ports.RelayHi))...)
	return h.waitForColdStartFeed()
}

// coldStartFeedArgs is the one ffmpeg command both cold-start feeders use,
// differing only in the URL — srtFeedArgs' arrangement, for srtFeedArgs'
// reason: what makes the two arms comparable is that the bytes are the same,
// and two commands maintained side by side would eventually not be.
//
// `-f mpegts` before the output URL on both, because the SRT side cannot infer
// a container for a connection it has not made yet and a set that carried it
// only there would be a set with a gotcha in it.
func (h *Harness) coldStartFeedArgs(size string, rate int, url string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%s:rate=%d", size, rate),
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
	args = append(args, h.videoEncoder()...)
	return append(args, "-c:a", "aac", "-b:a", "128k", "-ac", "1", "-f", "mpegts",
		url, "-progress", "pipe:1", "-nostats")
}

func (h *Harness) waitForColdStartFeed() time.Time {
	h.t.Helper()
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
	// No scrape of the harness's own may ride the drain this signal starts: one
	// in flight when a spent deadline reaches the control phase is joined onto
	// the overrun line as that listener's (dev-1781). startNode re-arms it.
	h.stopWatchingChannelStarts()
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
		// On srt-caller the feeder, not the node, binds @SRT_PORT@ and still
		// holds it, so a reclaim would wait out udpPortLetGoWithin for nothing.
		if h.srtCaller && port == h.ports.SRT {
			continue
		}
		if err := h.reservation.reclaimUDP(port); err != nil {
			h.t.Logf("input port %d stays free while the node is down: %v", port, err)
		}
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
	case "standby":
		return h.ports.RelayStandby, h.ports.Standby
	}
	h.t.Fatalf("no such leg %q: the harness bridges hi, mid, lo and standby", leg)
	return 0, 0
}

// cutLeg and restoreLeg interrupt one named leg.
//
// An earlier lo-only shape was not a decision so much as the only leg anything had
// needed to cut, and it quietly bounded what the harness could measure: on
// test/live/ladder.cue.tmpl the audio track `a-main` rides the *hi* leg beside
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
	// lanes that cut. The two counters dev-79 was about are untouched by this and
	// stay at zero here.
	h.expectsDiscards("ingest-demux",
		"cutting a leg can leave the demux half a PES packet, which it drops")
	// The packager edge on the same reasoning: whether the cut leaves a hole
	// inside an open position, which GEN-8 cuts short there, depends on where it
	// lands, so it is declared by the call that makes it possible (dev-658).
	h.expectsTruncationDiscards(anyAmount, "a cut leg can leave a hole inside an open position")
	h.expectsWarning("a transport packet on this input could not be demuxed",
		"the same half a PES packet, announced once per branch")
	// The close and the reclaim run under one hand-over read lock, so the relay
	// port passes from the tap back to the reservation without ever being a
	// number the kernel could hand to anybody else: no `:0` here runs in
	// between, and reclaimUDP waits out the few milliseconds Darwin keeps the
	// port bound after a close (udpbind_test.go) instead of losing to them.
	portHandover.RLock()
	defer portHandover.RUnlock()
	tap.Close()
	delete(h.taps, leg)
	relay, _ := h.legPorts(leg)
	if err := h.reservation.reclaimUDP(relay); err != nil {
		h.t.Logf("relay port %d stays free while the %s leg is cut: %v", relay, leg, err)
	}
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
	if h.redundancy {
		// The standby leg is tapped like any other, which is what lets the
		// redundancy lane cut and restore the *active* twenty times without
		// touching either encoder (ING-13).
		if err := h.startTap("standby", h.ports.RelayStandby, h.ports.Standby); err != nil {
			return err
		}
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

// waitForPoll is how long WaitFor sleeps between two observations, so a
// condition that became true just after one is seen up to this much later.
const waitForPoll = 100 * time.Millisecond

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
		case <-time.After(waitForPoll):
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
	signalGroup(p, syscall.SIGINT)
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		signalGroup(p, syscall.SIGKILL)
		<-p.done
	}
}

func (h *Harness) Close() {
	if h.closed {
		return
	}
	h.closed = true
	h.stopWatchingChannelStarts()
	// Before the node is stopped, because the sweep scrapes /metrics.
	h.assertQuiet()
	if h.stopSuccessor() {
		stopProcess(h.node)
	}
	stopProcess(h.feed)
	stopProcess(h.standbyFeed)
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
	for _, port := range []int{h.ports.Hi, h.ports.Mid, h.ports.Lo,
		h.ports.RelayHi, h.ports.RelayMid, h.ports.RelayLo,
		h.ports.Standby, h.ports.RelayStandby} {
		if port == 0 || h.reservation.holdsUDP(port) {
			continue
		}
		if err := udpPortLetGo(port); err != nil {
			h.t.Errorf("owned UDP port %d remains bound: %v", port, err)
		}
	}
	h.reservation.release()
	if h.t.Failed() {
		h.persistReport("failure", nil)
	}
}

// udpPortLetGo reports whether 127.0.0.1:port binds again within
// udpPortLetGoWithin, and names the holders when it does not. A leaked socket is
// still bound at the deadline; Darwin's linger after a close (up to 1.25 s under
// load, dev-470) is not.
func udpPortLetGo(port int) error {
	socket, err := bindUDPPort(port)
	if err != nil {
		return err
	}
	return socket.Close()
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
	if h.sender != "" {
		report["sender"] = h.sender
	}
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

// startSamplerFor runs test/tsfeed/sample.py against this harness's node for at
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
	return startSamplerForChannel(t, h, seconds, "ladder", tracks...)
}

// startSamplerForChannel is startSamplerFor with the channel named, for the
// lanes whose channels are not called "ladder". Only sample.py's per-channel
// columns follow the name: RSS, goroutines and the fd count are read from the
// process and the unlabelled go_goroutines series, so a twenty-channel run
// watching one channel's freshness still watches the whole node's growth.
func startSamplerForChannel(t *testing.T, h *Harness, seconds int, channel string, tracks ...string) *Process {
	t.Helper()
	sampler := startProcess(t, "sample.py", "python3",
		filepath.Join(repoRoot(t), "test", "tsfeed", "sample.py"),
		"--control", h.controlBase, "--pid", strconv.Itoa(h.node.cmd.Process.Pid),
		"--duration", strconv.Itoa(seconds), "--channel", channel,
		"--tracks", strings.Join(tracks, ","))
	t.Cleanup(func() { stopProcess(sampler) })
	return sampler
}

// sampleRow and parseSamplerOutput live in the untagged half of this package
// (probe_test.go), because the column ordering they depend on is checked by a
// unit test that has to run inside `make check`.
