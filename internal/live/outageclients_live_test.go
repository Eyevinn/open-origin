//go:build live

package live

import (
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/datarhei/gosrt"
)

// The outage clients and readings the transport matrix's scenarios share,
// and the SRT one that only this transport can offer.
//
// This file was `srtloss_live_test.go`, two bespoke SRT lanes and the helpers
// they needed. The lanes are now two rows of the transport matrix
// (matrix_live_test.go), which runs the same claims over four transports; what
// stayed is everything that is not a claim: a way to freeze a process, a way
// to read the instant a channel decided to fill, the refusal series a door
// exports, and the SRT flapper — a relay this process owns, so that a cut is
// one Close and a return is one Dial under an encoder that never restarts.
//
// The flapper is still SRT's own and cannot be generalised: it is the only
// transport of the four where a connection can be dropped and re-dialled
// *beneath* a healthy encoder, because on eRTMP and CMAF-Ingest the encoder is
// the connection and on UDP there is none. matrixRun.flapper picks between the
// three shapes.

// srtLossStreamID is the route all three templates in this file declare. It is
// `srt.cue.tmpl`'s, because these channels are that channel with one field
// changed, and internal/ingest matches it exactly.
const srtLossStreamID = "ladder/hi"

// waitForFillerDecision is the instant the channel itself decided to fill,
// taken from the `state.change` record's own `changed` field and no earlier
// than `since`.
//
// It is not waitForFillerState, and the difference is the whole of what these
// lanes measure. That helper returns the `filler.opened` record, whose instant
// is the *span's* — a span begins at a grid position, so a cut 68 ms after the
// channel went LIVE opens a span 1.7 s later and a lane reading it would
// conclude the report had taken 1.7 s (measured, on this lane's first run).
// The decision is what the report drives, it is recorded to the microsecond,
// and it is what "the fill opens on the report rather than on the timeout" is
// a claim about.
//
// The metric is still the gate, because it is the readiness signal the rest of
// this suite waits on; the record is read inside the same poll so that a state
// observed before its line reached this process's buffer is waited out rather
// than missed.
func waitForFillerDecision(t *testing.T, h *Harness, since time.Time) time.Time {
	t.Helper()
	var decided time.Time
	h.WaitFor(30*time.Second, "the channel's own FILLER decision after the outage began",
		func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, string(body), err
			}
			if !strings.Contains(string(body), `open_origin_channel_state{channel="ladder",state="FILLER"} 1`) {
				return false, "state not yet FILLER", nil
			}
			for _, record := range recordsOfType(timelineRecords(t, h), "state.change") {
				if state, _ := record.Payload["state"].(string); state != "FILLER" {
					continue
				}
				if changed := payloadInstant(t, record, "changed"); !changed.Before(since) {
					decided = changed
					return true, "decided", nil
				}
			}
			return false, "FILLER reported with no state.change record after the outage began", nil
		})
	return decided
}

// pauseProcess freezes a feeder where it stands, and it is the only way to
// produce the outage the wedged lane is about: a connection that is still bound
// and still silent. Killing the process closes the connection, which is the
// other lane's shape entirely.
//
// The whole group is signalled, for the reason stopProcess signals it: a feeder
// may be a shell or a `go run` with the real program underneath, and a signal
// to the leader alone would stop the wrong half. The instant is taken before
// the signal so that every interval measured from it is at least as long as the
// real one.
func pauseProcess(t *testing.T, p *Process) time.Time {
	t.Helper()
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		t.Fatal("there is no feeder to freeze")
	}
	at := time.Now()
	signalGroup(p, syscall.SIGSTOP)
	return at
}

// killFrozenProcess ends what pauseProcess froze, without thawing it. A feeder
// left stopped would survive its own t.Cleanup: SIGINT does not run in a
// stopped process, so stopProcess would wait out its three seconds and SIGKILL
// it, and the run would pay that per lane. A thawed one is worse: it sends
// again, its media lands in the fill the lane has just measured, and the sink
// edge drops it before the teardown sweep reads the counters (dev-1736). The
// lane's measurement ends at the fill, so the feeder ends there, by the one
// signal a stopped process does not wait to receive.
func killFrozenProcess(t *testing.T, p *Process) {
	t.Helper()
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		t.Fatal("there is no feeder to end")
	}
	signalGroup(p, syscall.SIGKILL)
	<-p.done
}

// srtLossLogInstant lifts the timestamp off any node log line. The node logs UTC
// with millisecond precision (`logging: utc: true` in every template), which is
// the same shape timelineLine reads and the same resolution — so an interval
// measured between a log line and a timeline record is measured in one clock.
var srtLossLogInstant = regexp.MustCompile(`^time=(\S+) `)

// firstNodeLineAfter is when the node first logged a line carrying match at or
// after `since`, and whether it ever did.
//
// The `since` bound is not decoration. Every lane here cuts more than once —
// the flap does it a dozen times, the wedged lane's recovery does it again —
// and a search from the top of the log would answer with the first cut's line
// for every later measurement, which is a green assertion about the wrong
// instant.
func firstNodeLineAfter(t *testing.T, h *Harness, match string, since time.Time) (time.Time, bool) {
	t.Helper()
	for _, line := range strings.Split(processText(h.node), "\n") {
		if !strings.Contains(line, match) {
			continue
		}
		fields := srtLossLogInstant.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if fields == nil {
			t.Fatalf("a node log line carries no timestamp:\n%s", line)
		}
		at, err := time.Parse("2006-01-02T15:04:05.999Z", fields[1])
		if err != nil {
			t.Fatalf("a node log line's timestamp %q did not parse: %v", fields[1], err)
		}
		// Truncated to the logged millisecond, so a line logged inside the same
		// millisecond as the signal counts as after it.
		if !at.Before(since.Truncate(time.Millisecond)) {
			return at, true
		}
	}
	return time.Time{}, false
}

// refusalSeries is every refusal series in a scrape, sorted, for the record.
// The lanes log this rather than only asserting on it: which reasons a door
// refused under is the diagnosis the runbook asks an operator to read first,
// and a lane that asserted the reason and threw the counts away would leave the
// next reader re-running it to see them.
func refusalSeries(body string) []string {
	var series []string
	for name, value := range ParseMetrics([]byte(body)) {
		if strings.HasPrefix(name, "open_origin_ingest_refusals_total{") {
			series = append(series, fmt.Sprintf("%s = %v", name, value))
		}
	}
	sort.Strings(series)
	return series
}

// refusalReasons is the distinct reason labels in a scrape's refusal series.
var refusalReason = regexp.MustCompile(`open_origin_ingest_refusals_total\{[^}]*reason="([^"]+)"`)

func refusalReasons(body string) []string {
	seen := map[string]bool{}
	for name := range ParseMetrics([]byte(body)) {
		if fields := refusalReason.FindStringSubmatch(name); fields != nil {
			seen[fields[1]] = true
		}
	}
	reasons := make([]string, 0, len(seen))
	for reason := range seen {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	return reasons
}

// srtFlapper is the flapping lane's feed path: one long-lived ffmpeg paces a
// committed capture at a UDP socket this process owns, and this relays each
// datagram onto an SRT connection it can drop and re-dial per cycle.
//
// The split is what makes the flap a *connection* flapping rather than an
// encoder restarting. ffmpeg replays loopableCapture's copy of `capture.ts`
// with `-c copy`, so the timestamps are continuous across every cycle and every
// lap (dev-1394), and the channel's anchor survives the whole flap; the SRT
// connection is this process's, so a cut is
// one `Close` and a return is one `Dial` — which is also what makes the
// attempt accounting exact, since every attempt the door sees is one this type
// counted.
type srtFlapper struct {
	h        *Harness
	source   *net.UDPConn
	address  string
	datagram []byte

	closeOnce sync.Once

	mu   sync.Mutex
	conn srt.Conn

	// attempts, admitted and refused are this side's own count of what it
	// asked the door for, held against the door's counter.
	attempts, admitted, refused int

	// firstAdmitted is when the door first admitted this source, which is the
	// instant the attempt window is measured from: limits.go records only
	// admitted attempts, so the budget frees its first slot one minute after
	// this and not one minute after the last dial.
	firstAdmitted time.Time
}

// srtRelayTimelineOffset is how far the relay's replay moves its timeline, and
// what it has to clear is DriftTolerance plus a segment, so the relay's first
// unit is a break the node re-anchors on. Ten seconds is the redundancy rig's
// distance between two encoders (startRedundantFeeds).
const srtRelayTimelineOffset = 10 * time.Second

// newSRTFlapper takes the reserved input port for its own use, starts the
// replay, and starts relaying. It does not connect: the first dial is the
// lane's own, so that the initial connect is counted like every other.
//
// The UDP port is the harness's `Hi`, adopted from the reservation rather than
// bound: the reservation has held it since the kernel picked it, and taking the
// socket means there is no window in which the number is free for another
// harness's `:0` to be handed (dev-58). This template names no UDP input, so the
// node never wanted it.
func newSRTFlapper(t *testing.T, h *Harness) *srtFlapper {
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
	f := &srtFlapper{
		h:        h,
		source:   source,
		address:  fmt.Sprintf("127.0.0.1:%d", h.ports.SRT),
		datagram: make([]byte, 2048),
	}
	t.Cleanup(f.close)

	// `-c copy` and not an encode, for startSRTIdentityFeed's reason turned to
	// this lane's purpose: a re-encode would make every cycle's media different
	// and would spend a core per flap on a box already running four harnesses.
	//
	// Offset by srtRelayTimelineOffset, because this replay is a second encoder
	// and must not read as the first one continued (dev-469). Both begin where
	// every ffmpeg does, 1.4 s, and a matrix sender stopped 1.6 s into its run
	// leaves its timeline a fraction of a second behind where this replay's
	// stands when it dials, so the node took the replay for the sender carrying
	// on — a step inside DriftTolerance — on the sender's anchor, 1.6 s of
	// outage later than its timestamps say. Audio then arrived 4.1 s behind its
	// grid positions, past the backstop's 2·d, and the archive refused each tail
	// the backstop had already completed short (dev-471). Since dev-476 a return like
	// that re-anchors instead, and latereturn_live_test.go is the lane that
	// asserts it; the offset stays, because what this lane measures is a flap
	// under one encoder and not a splice of two.
	h.feed = startProcess(t, "ffmpeg udp replay", "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-re", "-stream_loop", "-1",
		"-i", loopableCapture(t, t.TempDir()),
		"-map", "0", "-c", "copy",
		"-output_ts_offset", fmt.Sprintf("%.3f", srtRelayTimelineOffset.Seconds()),
		"-f", "mpegts",
		fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", h.ports.Hi),
		"-progress", "pipe:1", "-nostats")
	h.WaitFor(20*time.Second, "the replay feed's progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
	go f.relay()
	return f
}

// relay forwards each datagram onto the connection, if there is one. A datagram
// that arrives while the connection is cut is dropped on the floor, which is
// what a real encoder's would be: the encoder does not stop producing because
// its uplink is down.
//
// One datagram is one SRT message, 1316 bytes — seven transport packets, which
// is the payload internal/ingest's packets() takes unchanged and what every
// other feeder in this suite sends.
func (f *srtFlapper) relay() {
	for {
		n, err := f.source.Read(f.datagram)
		if err != nil {
			return
		}
		f.mu.Lock()
		if f.conn != nil {
			if _, err := f.conn.Write(f.datagram[:n]); err != nil {
				// The far side went away without this side asking. The next
				// dial re-establishes; dropping the handle here is what stops
				// the relay writing into a dead connection once a datagram.
				_ = f.conn.Close()
				f.conn = nil
			}
		}
		f.mu.Unlock()
	}
}

// connect is the first dial, and it fails the lane rather than returning: a
// door that refuses the very first connect has nothing for the rest of the lane
// to measure.
func (f *srtFlapper) connect(t *testing.T) {
	t.Helper()
	if err := f.dial(); err != nil {
		t.Fatalf("the door refused this lane's first connect: %v", err)
	}
}

// dial makes one connection attempt and records what the door did with it.
//
// A rejection is what gosrt reports as "connection rejected", which is the same
// classification the hostile lane makes and for the same reason: a dial that
// failed locally or never completed is not one of the door's refusals and must
// not be counted as one.
func (f *srtFlapper) dial() error {
	config := srt.DefaultConfig()
	config.StreamId = srtLossStreamID
	config.ConnectionTimeout = 3 * time.Second
	conn, err := srt.Dial("srt", f.address, config)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if err != nil {
		f.refused++
		return err
	}
	f.admitted++
	if f.firstAdmitted.IsZero() {
		f.firstAdmitted = time.Now()
	}
	if f.conn != nil {
		_ = f.conn.Close()
	}
	f.conn = conn
	return nil
}

// disconnect cuts the connection and returns the instant it did, taken before
// the close so that an interval measured from it is never flattered.
func (f *srtFlapper) disconnect() time.Time {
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

// close ends the relay and gives the port back. The lane calls it before
// Harness.Close, because that function checks that the ports this harness
// handed out were let go and the relay is holding one of them; the t.Cleanup is
// the net under a lane that fails before it gets there, which is why this is
// idempotent.
func (f *srtFlapper) close() {
	f.closeOnce.Do(func() {
		f.disconnect()
		_ = f.source.Close()
	})
}
