//go:build live

package live

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// This file's one scenario shells out to the committed, seeded
// test/tsfeed/corruption-plan.txt over test/tsfeed/tsfeed.py, replaying a
// deliberately malformed transport stream against a running channel.

// TestACommittedCorruptionPlanNeverRestartsTheChannel proves the channel
// survives every phase the plan declares: the feeder must complete through a
// final clean phase while production, freshness, and track-missing all recover
// with the feeder still active (not merely absent), the node process must not
// exit or log a panic, the restart counter must not move, and refusal/drop/PTS-
// implausibility accounting must actually have moved — a plan that corrupted
// nothing and passed anyway would prove nothing about the channel's tolerance
// for it.
func TestACommittedCorruptionPlanNeverRestartsTheChannel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill")
	h.expectsFillerReturnDiscards(anyAmount, "the corruption plan takes the feed down long enough to fill, and its return lands in "+
		"filled positions: 593 units in the run that first counted it")
	h.expectsTruncationDiscards(anyAmount, "a corrupted packet is a hole inside a position: 43 units in the run that first counted it")
	// This lane is the one place the zero-tolerance counters are meant to move:
	// the assertion below is that they *did*, because a plan that corrupted
	// nothing and passed would prove nothing. Declaring every one the plan's
	// damage can reach rather than the ones a given seed happens to reach — the
	// report-only pass moved only dropped units — keeps the declaration a
	// statement about the plan rather than about one run of it. The plan damages
	// the stream, so its drops are the demux's (never the merge's below it), and
	// the disk tier's refusals are not among them (dev-1034).
	const damage = "the committed corruption plan replays a deliberately malformed stream, and this lane asserts the accounting moved"
	for _, counter := range []string{"open_origin_segments_refused_total", "open_origin_pts_implausible_total", "open_origin_units_unanchorable_total"} {
		h.expectsCounterToMove(counter, damage)
	}
	h.expectsDiscards("ingest-demux", damage)
	h.expectsReanchors("ladder", 2, "feed swap or return from the plan's outage", requiredAtEvents, "the plan's "+
		"feeder takes over on a timeline of its own, and returns from the fill its loss phases open: one re-anchor "+
		"at each in each of the four archived runs (dev-1674)")
	h.expectsReanchorDiscards(boundedByEvents, "a corrupted timestamp the plan corroborates is re-anchored on, and the units no Interval "+
		"can place are discarded: 3 units in the run that first counted it (dev-645)")
	h.expectsWarning("a datagram on this input is not a transport stream",
		"the plan's sync-loss phases send bytes that are not transport packets")
	h.expectsWarning("a transport packet on this input could not be demuxed",
		"the plan's PSI and PES corruption phases send packets the demux cannot read")
	// The pts phase is the one whose damage passes the demuxer. Since dev-727 the
	// timing stage counts a flip of any bit the phase draws, either way, on
	// pts_implausible_total and drops the unit: the capture carries one
	// timestamp per PES, so the flipped unit's step leaves the timeline its
	// neighbours agree on. Before dev-727 a timestamp stepped back a few seconds
	// was placed on a position the channel had already closed, refused by the
	// packager where it arrived and by the store where it would have rewritten
	// completed bytes (A7), and these two lines were where it landed. They stay
	// declared, as permissions the sweep does not require, for whatever the
	// phase still steps back by less than the tolerance. Both are the fault
	// being absorbed (ING-12), and the lane asserts the counter beside them
	// moved.
	h.expectsWarning("packager: refusing a unit for a position already settled",
		"the plan's pts phase steps a PTS back onto a position the packager has already closed")
	h.expectsWarning("the archive refused this track's segment",
		"the plan's pts phase steps a PTS back onto a position the store has already completed, and the refusal is segments_refused_total's own log line")
	waitForLive(t, h, "v1080", "a-main")
	key := `open_origin_channel_restarts_total{channel="ladder"}`
	before, _, _, _ := h.metric(key)
	h.stopFeed()
	planBody, err := os.ReadFile(filepath.Join("..", "..", "test", "tsfeed", "corruption-plan.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var plans []string
	for _, line := range strings.Split(string(planBody), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			plans = append(plans, line)
		}
	}
	if len(plans) != 1 {
		t.Fatalf("corruption plan contains %d executable lines, want exactly one", len(plans))
	}
	plan := plans[0]
	duration := os.Getenv("LIVE_CORRUPTION_SECONDS")
	if duration == "" {
		duration = "48"
	}
	durationSeconds, err := strconv.ParseFloat(duration, 64)
	if err != nil || durationSeconds <= 0 {
		t.Fatalf("LIVE_CORRUPTION_SECONDS must be a positive number, got %q", duration)
	}
	planDeadline := time.Duration(durationSeconds*float64(time.Second)) + 30*time.Second
	h.feed = startProcess(t, "tsfeed corruption", "python3", filepath.Join("..", "..", "test", "tsfeed", "tsfeed.py"),
		"--file", filepath.Join("..", "channel", "testdata", "capture.ts"), "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi), "--plan", plan, "--duration", duration, "--seed", "20260820", "--loop")
	waitForLive(t, h, "v1080", "a-main")
	baselineBody, _ := h.metrics()
	baseline := ParseMetrics(baselineBody)
	producedKey := `open_origin_segments_produced_total{channel="ladder",track="v1080"}`
	freshnessKey := `open_origin_segment_freshness_seconds{channel="ladder",track="v1080"}`
	missingKey := `open_origin_track_missing{channel="ladder",track="v1080"}`
	liveKey := `open_origin_channel_state{channel="ladder",state="LIVE"}`
	type phaseObservation struct {
		At           time.Time `json:"at"`
		Produced     float64   `json:"produced"`
		Freshness    float64   `json:"freshness"`
		Missing      float64   `json:"trackMissing"`
		Live         float64   `json:"live"`
		FeederActive bool      `json:"feederActive"`
		Metrics      string    `json:"metrics"`
	}
	var phaseEntry, recovery phaseObservation
	h.WaitFor(planDeadline, "final-clean phase recovers production, freshness, and track state before feeder exit", func() (bool, string, error) {
		feedLog := processText(h.feed)
		if strings.Count(feedLog, "-> clean") < 2 {
			return false, feedLog, nil
		}
		if h.feed.hasExited() {
			return false, "feeder exited before final-clean recovery was observed\n" + feedLog, nil
		}
		body, err := h.metrics()
		values := ParseMetrics(body)
		produced, producedOK := values[producedKey]
		freshness, freshnessOK := values[freshnessKey]
		missing, missingOK := values[missingKey]
		live, liveOK := values[liveKey]
		observed := phaseObservation{At: time.Now().UTC(), Produced: produced, Freshness: freshness, Missing: missing, Live: live, FeederActive: !h.feed.hasExited(), Metrics: string(body)}
		if phaseEntry.Metrics == "" {
			if !producedOK || !observed.FeederActive {
				return false, string(body), err
			}
			phaseEntry = observed
			return false, fmt.Sprintf("captured final-clean entry production=%.0f\n%s", produced, body), err
		}
		recovered := phaseEntry.FeederActive && observed.FeederActive && producedOK && produced > phaseEntry.Produced && freshnessOK && freshness < 4 && missingOK && missing == 0 && liveOK && live == 1
		if recovered {
			recovery = observed
		}
		return recovered, fmt.Sprintf("final-clean produced=%.0f->%.0f freshness=%v missing=%v live=%v feederExited=%t\n%s", phaseEntry.Produced, produced, freshness, missing, live, h.feed.hasExited(), body), err
	})
	if !phaseEntry.FeederActive || !recovery.FeederActive {
		t.Fatalf("final-clean evidence must retain an active feeder: entry=%+v recovery=%+v", phaseEntry, recovery)
	}
	h.WaitFor(planDeadline, "committed corruption plan completion", func() (bool, string, error) {
		return h.feed.hasExited(), processText(h.feed), nil
	})
	feedLog := processText(h.feed)
	exitErr := h.feed.exitStatus()
	if exitErr != nil {
		dir := h.persistReport("corruption-feeder-exit", map[string]any{"plan": plan, "finalCleanPhaseEntry": phaseEntry, "finalCleanRecovery": recovery, "feedLog": feedLog, "exitError": exitErr.Error()})
		t.Fatalf("tsfeed exited unsuccessfully: %v; evidence in %s", exitErr, dir)
	}
	for _, phase := range strings.Split(plan, ",") {
		mode := strings.SplitN(phase, ":", 2)[0]
		if !strings.Contains(feedLog, "-> "+mode) {
			t.Fatalf("tsfeed did not report committed phase %s\n%s", mode, feedLog)
		}
	}
	if !strings.Contains(feedLog, "done:") || !strings.Contains(feedLog, "-> clean") {
		t.Fatalf("tsfeed did not complete through final clean phase\n%s", feedLog)
	}
	after, ok, metrics, err := h.metric(key)
	values := ParseMetrics([]byte(metrics))
	// Each family the plan reaches deterministically, on its own, rather than
	// "any of the three". Every wire-shaped phase lands on the ingest-demux
	// edge. The pts phase — a timestamp damaged inside an intact PES header, the
	// one damage that passes the demuxer — is refused by the timing stage and
	// counted on pts_implausible_total whichever way it steps (dev-727). Before
	// dev-727 only the plausibility clamp counted it, when it stepped far (14 units
	// per run on 2026-09-21, the same 14 in seven runs), and a step back of a few
	// seconds reached the packager's settled-position guard instead. That guard
	// is a WARN line, declared above, and no counter — by design: the same guard
	// refuses a retired encoder's trailing audio at a resolution change (dev-186),
	// and a counter there would ticket A7 on healthy operation.
	// segments_refused_total, the *store* refusing a span, was reached by this
	// plan only when the deadline backstop's re-arm admitted a stepped-back unit
	// for a position the store had already completed: three runs in seven. It
	// stays declared, so the sweep permits it, and it is not required, so the
	// lane does not flake on a race. Under the eight wire-shaped phases
	// alone, drops moved by 1759 and neither downstream counter ever appeared,
	// and this check — then reading "any" — was green (dev-223).
	required := []string{"open_origin_dropped_units_total", "open_origin_pts_implausible_total"}
	var unmoved []string
	for _, family := range required {
		moved := false
		for metric, value := range values {
			if strings.HasPrefix(metric, family+"{") && value > baseline[metric] {
				moved = true
			}
		}
		if !moved {
			unmoved = append(unmoved, family)
		}
	}
	changed := len(unmoved) == 0
	if err != nil || !ok || after != before || !changed || h.node.hasExited() || strings.Contains(strings.ToLower(processText(h.node)), "panic") {
		dir := h.persistReport("corruption-mismatch", map[string]any{"before": before, "after": after, "baselineMetrics": string(baselineBody), "finalCleanPhaseEntry": phaseEntry, "finalCleanRecovery": recovery, "metrics": metrics, "plan": plan, "feedLog": feedLog, "exitError": fmt.Sprint(exitErr), "unmoved": unmoved})
		t.Fatalf("corruption contract: restart %.0f->%.0f present=%t accountingChanged=%t (unmoved: %v) nodeExited=%t err=%v; evidence in %s", before, after, ok, changed, unmoved, h.node.hasExited(), err, dir)
	}
	dir := h.persistReport("corruption-success", map[string]any{"before": before, "after": after, "baselineMetrics": string(baselineBody), "finalCleanPhaseEntry": phaseEntry, "finalCleanRecovery": recovery, "metrics": metrics, "plan": plan, "feedLog": feedLog, "exitError": fmt.Sprint(exitErr)})
	t.Logf("final-clean production advanced %.0f -> %.0f while feeder remained active; evidence in %s", phaseEntry.Produced, recovery.Produced, dir)
	h.Close()
}

// TestAPTSFlippedUnderTheClampIsCountedOnceAndFillsNothing is dev-727, live. A
// relay between the cell's sender and the node flips one bit of one video
// PES's PTS, inside an otherwise intact header: on a feed with B-frames a PES
// carrying a DTS as well, which stays intact; on one without, a PES carrying
// the PTS alone, where the demux makes DTS = PTS and the flip moves both.
//
// **The claim:** the flipped unit is counted on open_origin_pts_implausible_total
// once, on the video, and dropped, and no position of either track is filled.
// Before dev-727 a bit-20 flip (11.7 s) was placed positions off, uncounted:
// forward it held the video in the pacer behind it and about 6 s of slate went
// out on the picture with the programme's sound under it; backward it landed
// on a position already settled and the open one was completed short.
func TestAPTSFlippedUnderTheClampIsCountedOnceAndFillsNothing(t *testing.T) {
	for _, dir := range []int{+1, -1} {
		name := map[int]string{+1: "forward", -1: "backward"}[dir]
		runCell(t, name, cellShape{transport: "udp", framing: "ts"}, false, 1,
			func(t *testing.T, sender string) { ptsFlipLane(t, sender, 20, dir) })
	}
}

func ptsFlipLane(t *testing.T, sender string, bit, dir int) {
	r := startMatrix(t, scenarioSpec{Transport: "udp", LossTimeout: "10s"}, sender)
	r.expectsCounterToMove("open_origin_pts_implausible_total",
		"the lane flips one PTS bit on purpose, and asserts this counter moved by exactly one")
	r.expectsTruncationDiscards(anyAmount, "the dropped unit is a hole in its position, which the packager cuts short "+
		"there, dropping the rest of that position's media: the held picture dev-727 accepts for not "+
		"re-stamping the unit (TIME-8), 19 to 46 units in the run that first counted it")
	relay := newFlipRelay(t, r, sender == bframeSender || sender == "tsduck")
	waitForLive(t, r.Harness, r.tracks()...)
	waitForPublishedHLSPlaylists(t, r.Harness)
	// Past the hysteresis window the cold start's adoption opened, so the flip
	// lands on a channel producing the relay's media.
	time.Sleep(flapWindow)

	before := ParseMetrics(mustScrape(t, r.Harness))
	flipped := relay.arm(t, bit, dir)
	t.Logf("flipped bit %d %+d of a video PTS: %d -> %d (DTS %d)", bit, dir, flipped.from, flipped.to, flipped.dts)
	// Long enough for a forward flip's hold to have shown: the flip's own
	// size, and the deadline grace past it.
	time.Sleep(time.Duration(1<<bit)*time.Second/90000 + 4*matrixSegment)
	after := ParseMetrics(mustScrape(t, r.Harness))

	implausible := seamLoss(after, before, "open_origin_pts_implausible_total", r.tracks())
	if implausible[r.video] != 1 || implausible[r.audio] != 0 {
		t.Errorf("the flip moved open_origin_pts_implausible_total by %.0f on the video and %.0f on the audio, "+
			"want 1 and 0", implausible[r.video], implausible[r.audio])
	}
	filled := seamLoss(after, before, "open_origin_segments_filled_total", r.tracks())
	for track, n := range filled {
		if n != 0 {
			t.Errorf("%.0f positions of %s were filled after the flip, want none: something held the "+
				"track behind the flipped unit", n, track)
		}
	}
	dir0 := r.persistReport("pts-flip", map[string]any{
		"sender": sender, "bit": bit, "dir": dir, "from": flipped.from, "to": flipped.to, "dts": flipped.dts,
		"implausible": implausible, "filled": filled,
		"missed": seamLoss(after, before, "open_origin_segments_missed_deadline_total", r.tracks()),
	})
	t.Logf("evidence in %s", dir0)
	relay.close()
	r.Close()
}

// flipRelay sits between the cell's sender and the harness's relay port and,
// once armed, XORs one bit of the PTS of the next video PES of its shape whose
// bit moves it in the asked direction.
type flipRelay struct {
	source *net.UDPConn
	target *net.UDPAddr

	mu       sync.Mutex
	bit, dir int
	armed    bool
	// withDTS flips a PES carrying a DTS as well (a feed with B-frames);
	// otherwise one carrying the PTS alone.
	withDTS bool
	result  flipResult
	fired   chan struct{}
	dialErr error

	closeOnce sync.Once
}

type flipResult struct {
	from, to, dts uint64
}

// newFlipRelay binds the relay's socket and starts the cell's sender at it,
// through the matrix's own launchSender with the relay's port standing in for
// the harness's relay port for that one call.
func newFlipRelay(t *testing.T, r *matrixRun, withDTS bool) *flipRelay {
	t.Helper()
	source, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	f := &flipRelay{source: source, withDTS: withDTS, fired: make(chan struct{}),
		target: &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: r.ports.RelayHi}}
	t.Cleanup(f.close)
	go f.run()
	relayHi := r.ports.RelayHi
	r.ports.RelayHi = source.LocalAddr().(*net.UDPAddr).Port
	what, marker := r.launchSender(defaultMatrixFeed())
	r.ports.RelayHi = relayHi
	r.WaitFor(60*time.Second, what, func() (bool, string, error) {
		log := processText(r.feed)
		return strings.Contains(log, marker), log, nil
	})
	return f
}

func (f *flipRelay) arm(t *testing.T, bit, dir int) flipResult {
	t.Helper()
	f.mu.Lock()
	f.bit, f.dir, f.armed = bit, dir, true
	f.mu.Unlock()
	select {
	case <-f.fired:
	case <-time.After(2*time.Duration(1<<bit)*time.Second/90000 + 5*time.Second):
		// The asked bit holds each value for 2^bit ticks, so the first PES whose
		// bit can move the asked way comes within one full period of it.
		t.Fatalf("the relay found no video PES (with a DTS: %t) whose PTS bit %d it could flip %+d",
			f.withDTS, bit, dir)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dialErr != nil {
		t.Fatalf("the flip relay could not dial the harness's relay port: %v", f.dialErr)
	}
	return f.result
}

func (f *flipRelay) run() {
	out, err := net.DialUDP("udp4", nil, f.target)
	if err != nil {
		f.dialErr = err
		close(f.fired)
		return
	}
	defer out.Close()
	// A whole UDP datagram, so nothing a sender writes is truncated.
	buffer := make([]byte, 65536)
	for {
		n, err := f.source.Read(buffer)
		if err != nil {
			return
		}
		body := buffer[:n]
		f.mu.Lock()
		if f.armed {
			for at := 0; at+188 <= len(body); at += 188 {
				if f.flip(body[at : at+188]) {
					f.armed = false
					close(f.fired)
					break
				}
			}
		}
		f.mu.Unlock()
		_, _ = out.Write(body)
	}
}

// flip XORs one bit of the PTS of a video PES of the relay's shape, and only
// where the XOR moves it in the asked direction (the bit is clear for +1 and
// set for −1), so the step is the asked one. ISO/IEC 13818-1 2.4.3.7's layout,
// as test/tsfeed's flip_pts_bit reads it.
func (f *flipRelay) flip(p []byte) bool {
	if p[0] != 0x47 || p[1]&0x40 == 0 {
		return false
	}
	at := 4
	control := p[3] >> 4 & 3
	if control == 0 || control == 2 {
		return false
	}
	if control == 3 {
		// A PES its adaptation field marks random access is the GOP's IDR:
		// dropping it fills a position, which is not this lane's subject.
		if p[4] > 0 && p[5]&0x40 != 0 {
			return false
		}
		at += 1 + int(p[4])
	}
	if at+19 > len(p) || p[at] != 0 || p[at+1] != 0 || p[at+2] != 1 {
		return false
	}
	want := byte(0x80)
	if f.withDTS {
		want = 0xc0
	}
	if id := p[at+3]; id < 0xe0 || id > 0xef || p[at+7]&0xc0 != want {
		return false
	}
	read := func(q []byte) uint64 {
		return uint64(q[0]&0x0e)<<29 | uint64(q[1])<<22 | uint64(q[2]&0xfe)<<14 | uint64(q[3])<<7 | uint64(q[4]>>1)
	}
	pts := read(p[at+9 : at+14])
	dts := pts
	if f.withDTS {
		dts = read(p[at+14 : at+19])
	}
	if set := pts&(1<<f.bit) != 0; (f.dir > 0) == set {
		return false
	}
	var byteAt, shift int
	switch b := f.bit; {
	case b >= 30:
		byteAt, shift = 0, b-30+1
	case b >= 22:
		byteAt, shift = 1, b-22
	case b >= 15:
		byteAt, shift = 2, b-15+1
	case b >= 7:
		byteAt, shift = 3, b-7
	default:
		byteAt, shift = 4, b+1
	}
	p[at+9+byteAt] ^= 1 << shift
	f.result = flipResult{from: pts, to: read(p[at+9 : at+14]), dts: dts}
	return true
}

func (f *flipRelay) close() {
	f.closeOnce.Do(func() { _ = f.source.Close() })
}
