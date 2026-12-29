//go:build live

package live

import (
	"bytes"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// This file is the two-encoder ladder (dev-1255): one ffmpeg per rendition, so the
// legs are stamped by separate encoders rather than fanned out of one, which is
// every other ladder lane's sender (startFeedWithSizes). Each leg has its own
// constant timestamp offset and its own millisecond jitter. The legs share the
// host clock, so the rig makes constant offset and independent jitter, not
// independent drift: no lane built on it may claim two crystals diverging.
//
// Each leg's offset and jitter are on its video timestamps. The offset is
// -output_ts_offset, so a leg carrying the audio track moves its audio too. Every
// leg sets -avoid_negative_ts disabled: by default a leg carrying AAC starts its
// video 1024 samples late, 21.3 ms at 48 kHz, so that the audio's priming
// starts at the muxer's origin (measured 2026-10-26: 127920 against 126000), and
// that would be an offset nobody set. The
// jitter is ffmpeg's setts bitstream filter, and two facts about it decide its
// expression, measured on 2026-10-26 (dev-1255's checks):
//
//   - The filter sees the encoder's time base, not milliseconds: on libx264 at
//     25 fps, TS+90 moves a PTS by 90 frames. The leg sets the encoder's time
//     base to 1/1000, so one unit is one millisecond, as on an RTMP clock.
//   - random(0) keeps its state in the expression's variable 0, which starts at
//     0 in every process, so two legs with the same expression jitter in step.
//     Each leg stores its own seed there on its first packet.
//
// The draw is floor(random*(2J+1))-J, uniform over the 2J+1 integers in
// [-J, +J] as tsfeed's --jitter is. round(random*2J-J) is not: at J=1 it draws 0
// half the time. One draw serves PTS and DTS, which the harness's encoders keep
// equal: neither puts B-frames in (videoEncoderArgs).
//
// A leg with bframes is libx264 with that many B-frames in a fixed mini-GOP
// (b-adapt=0, no pyramid): in each GOP of 50, packet 0 is the IDR, packet
// 1+3j is a P frame and the two after it its B-frames, and the GOP's last
// packet a P of its own (measured on 2026-11-14 with ffprobe). Such a leg takes
// no jitter, since a draw made apart for PTS and for DTS would not keep the
// reorder, and its step is written on PTS and DTS apart: through ts=TS the
// encode came out with its PTS rising in decode order, the reorder lost
// (measured the same day). setts counts N in decode order, so a step at a
// B-frame moves it onto its P frame's PTS: stepAt names a P frame's packet.

// ladderLeg is one rendition of the two-encoder ladder.
type ladderLeg struct {
	// input is the channel input the leg publishes into and the tap it passes
	// on the way: "hi", "mid" or "lo".
	input string
	// size is the leg's coded size, as ffmpeg's -s:v takes it.
	size string
	// audio puts the channel's audio track on this leg as well.
	audio bool
	// offset moves every timestamp of the leg, in whole milliseconds.
	offset time.Duration
	// jitter is the most a video timestamp moves either way, in milliseconds,
	// drawn per packet; 0 is none.
	jitter int
	// seed starts the leg's jitter. Each leg needs its own, or the legs
	// jitter together.
	seed int
	// step moves the leg's timestamps, in whole milliseconds, from its
	// stepAt'th video packet on: a timeline step mid-run; 0 is none.
	step   time.Duration
	stepAt int
	// bframes is how many B-frames the leg's encode puts between its P
	// frames; 0 is the harness's encoder, which puts in none.
	bframes int
}

// ladderLegPort is the relay port each input's tap listens on, so a leg's
// datagrams pass its tap and the lane can read what the leg stamped.
func (h *Harness) ladderLegPort(input string) int { return *h.ladderLegRelay(input) }

// ladderLegRelay is the harness field holding ladderLegPort's port, for a
// caller that stands another port in for the tap's.
func (h *Harness) ladderLegRelay(input string) *int {
	switch input {
	case "hi":
		return &h.ports.RelayHi
	case "mid":
		return &h.ports.RelayMid
	case "lo":
		return &h.ports.RelayLo
	}
	h.t.Fatalf("no ladder input %q: hi, mid or lo", input)
	return nil
}

// startLadderSenders starts one ffmpeg per leg, then waits for each to encode. It
// is for a harness started with feedChoice.coldStart, which starts no feed of
// its own. The first leg is h.feed, so the harness's diagnostics carry its log;
// the rest stop with the test.
func (h *Harness) startLadderSenders(legs ...ladderLeg) {
	h.t.Helper()
	processes := make([]*Process, len(legs))
	for i, leg := range legs {
		processes[i] = h.startLadderProcess(leg)
	}
	for i, process := range processes {
		h.waitForLadderProcess(process, legs[i].input)
	}
}

// ladderStartGrace is the node's start grace on twoLegLadderDocument: five
// segments (internal/channel's startGraceSegments) of its 2 s segmentDuration.
// A strict channel fails a declared input that has sent nothing by then.
const ladderStartGrace = 5 * 2 * time.Second

// startLadderHiThenLo starts hi's sender and lo's together, and passes nothing
// of lo on to its tap until the channel has placed hi's video, so the channel
// anchors on hi whichever sender encodes first (dev-1390). Started one after the
// other, the start-ups added up: hi's, hi's placement, then lo's, an ffmpeg
// cold start of 1 to 3.5 s on a loaded Mac, overran the start grace and the
// channel failed lo absent (dev-2126). Together, the grace holds the longer
// start-up and hi's placement. The placement is waited for only that long,
// from this call. The harness returns within a 50 ms poll of the node printing
// "open-origin serving", which it prints just before it starts its channels, so
// the call and the channel's start are milliseconds apart, either way round.
// The node checks its deadline on a d/2 tick, so a lo released up to one tick
// past the grace can still arrive: the bound fails a run up to that tick early.
func (h *Harness) startLadderHiThenLo(hi, lo ladderLeg) {
	h.t.Helper()
	began := time.Now()
	h.startLadderProcess(hi)
	sender, release := h.startHeldLeg(lo)
	h.waitForHiPlaced(ladderStartGrace-time.Since(began), "the channel placing the hi leg's video inside its start grace, so it anchored on hi")
	release()
	h.waitForLadderProcess(sender, lo.input)
}

// waitForHiPlaced waits up to within for the twoencoders channel to place the
// hi leg's video, which it shows as a clock skew for v1080 on /metrics.
func (h *Harness) waitForHiPlaced(within time.Duration, what string) {
	h.t.Helper()
	h.WaitFor(within, what, func() (bool, string, error) {
		body, err := h.metrics()
		if err != nil {
			return false, err.Error(), nil
		}
		_, placed := ParseMetrics(body)[`open_origin_ingest_clock_skew_seconds{channel="twoencoders",track="v1080"}`]
		return placed, string(body), nil
	})
}

// startHeldLeg starts leg's sender through a relay that holds what the sender
// writes until release, then passes each datagram on held the same time, so
// the leg arrives whole and at its own pacing, as if it had started there.
func (h *Harness) startHeldLeg(leg ladderLeg) (*Process, func()) {
	h.t.Helper()
	var releasedAt time.Time
	released := make(chan struct{})
	release := sync.OnceFunc(func() { releasedAt = time.Now(); close(released) })
	h.t.Cleanup(release)
	return h.startRelayedLeg(leg, func(first time.Time) (time.Duration, bool) {
		<-released
		return max(0, releasedAt.Sub(first)), true
	}), release
}

// startRelayedLeg starts leg's sender through a relay that passes each datagram
// the sender writes on to the leg's tap, held the same time from when the
// relay read it. hold is asked that time once, when the first is read, and
// passes nothing on when it answers false. It is startHeldLeg's and
// startAimedLeg's one relay (dev-2185).
func (h *Harness) startRelayedLeg(leg ladderLeg, hold func(first time.Time) (time.Duration, bool)) *Process {
	h.t.Helper()
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = socket.Close() })
	relay := h.ladderLegRelay(leg.input)
	tap := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: *relay}
	type datagram struct {
		body []byte
		read time.Time
	}
	queue := make(chan datagram, 1<<12)
	go func() {
		defer close(queue)
		buffer := make([]byte, 64<<10)
		for {
			n, err := socket.Read(buffer)
			if err != nil {
				return
			}
			queue <- datagram{body: bytes.Clone(buffer[:n]), read: time.Now()}
		}
	}()
	go func() {
		first, ok := <-queue
		if !ok {
			return
		}
		held, pass := hold(first.read)
		for d, ok := first, pass; ok; d, ok = <-queue {
			time.Sleep(time.Until(d.read.Add(held)))
			// A datagram that fails to go is lost, as on a wire, and the
			// leg goes on: once the cleanup closes the socket the reader
			// closes the queue, so this ends within the hold.
			_, _ = socket.WriteToUDP(d.body, tap)
		}
		for range queue {
		}
	}()
	// The sender writes to the port that stands for the leg's tap, so the
	// relay's stands there for the one start, as startLadderLegsOnEach does,
	// restored by defer so that a failed start leaves Close's port check on
	// the tap's.
	defer func() { *relay = tap.Port }()
	*relay = socket.LocalAddr().(*net.UDPAddr).Port
	return h.startLadderProcess(leg)
}

// startLadderEncoder starts the legs from one ffmpeg, one output each, then
// waits for it to encode. Each output has its own encoder, size, offset and
// jitter, as startLadderSenders' legs do, and the outputs are written frame by
// frame together, so the exec race between two processes started one after the
// other (ladderOffset) is not between the legs' arrivals (dev-1454).
func (h *Harness) startLadderEncoder(legs ...ladderLeg) {
	h.t.Helper()
	var inputs []string
	for _, leg := range legs {
		inputs = append(inputs, leg.input)
	}
	h.waitForLadderProcess(h.startLadderProcess(legs...), strings.Join(inputs, "+"))
}

// startLadderProcess starts one ffmpeg writing one output per leg, to each
// leg's port. The first it starts is h.feed, unless the harness has one.
func (h *Harness) startLadderProcess(legs ...ladderLeg) *Process {
	h.t.Helper()
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25"}
	if slices.ContainsFunc(legs, func(leg ladderLeg) bool { return leg.audio }) {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000")
	}
	var inputs []string
	for _, leg := range legs {
		args = append(args, "-map", "0:v")
		if leg.audio {
			args = append(args, "-map", "1:a")
		}
		args = append(args, "-s:v", leg.size)
		if leg.bframes > 0 {
			if leg.jitter > 0 {
				h.t.Fatalf("ladder leg %s: a leg with B-frames takes no jitter", leg.input)
			}
			args = append(args, "-c:v", encoderX264, "-preset", "veryfast", "-bf", strconv.Itoa(leg.bframes),
				"-x264-params", "b-adapt=0:b-pyramid=none", "-g", "50", "-keyint_min", "50", "-sc_threshold", "0")
		} else {
			args = append(args, h.videoEncoder()...)
		}
		if leg.bframes > 0 && leg.step != 0 {
			step := fmt.Sprintf(`+if(gte(N\,%d)\,%d\,0)`, leg.stepAt, leg.step.Milliseconds())
			args = append(args, "-enc_time_base:v", "1:1000", "-bsf:v", "setts=pts=PTS"+step+":dts=DTS"+step)
		} else if leg.jitter > 0 || leg.step != 0 {
			ts := "TS"
			if leg.jitter > 0 {
				ts = fmt.Sprintf(`0*if(eq(N\,0)\,st(0\,%d)\,0)+TS+floor(random(0)*(2*%d+1))-%d`, leg.seed, leg.jitter, leg.jitter)
			}
			if leg.step != 0 {
				ts += fmt.Sprintf(`+if(gte(N\,%d)\,%d\,0)`, leg.stepAt, leg.step.Milliseconds())
			}
			args = append(args, "-enc_time_base:v", "1:1000", "-bsf:v", "setts=ts="+ts)
		}
		if leg.audio {
			args = append(args, "-c:a", "aac", "-b:a", "96k")
		}
		if leg.offset != 0 {
			args = append(args, "-output_ts_offset", strconv.FormatFloat(leg.offset.Seconds(), 'f', -1, 64))
		}
		args = append(args, "-avoid_negative_ts", "disabled", "-f", "mpegts", fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", h.ladderLegPort(leg.input)))
		inputs = append(inputs, leg.input)
		h.t.Logf("ladder leg %s: %s, offset %s, jitter ±%d ms, seed %d, step %s at video packet %d, %d B-frames",
			leg.input, leg.size, leg.offset, leg.jitter, leg.seed, leg.step, leg.stepAt, leg.bframes)
	}
	args = append(args, "-progress", "pipe:1", "-nostats")
	process := startProcess(h.t, "ffmpeg ladder "+strings.Join(inputs, "+"), "ffmpeg", args...)
	if h.feed == nil {
		h.feed = process
	} else {
		h.t.Cleanup(func() { stopProcess(process) })
	}
	return process
}

// waitForLadderProcess waits for one ladder ffmpeg to encode.
func (h *Harness) waitForLadderProcess(process *Process, legs string) {
	h.t.Helper()
	h.WaitFor(15*time.Second, "ladder leg "+legs+" encoding", func() (bool, string, error) {
		log := processText(process)
		return strings.Contains(log, "frame="), log, nil
	})
}

// videoPTS is every video PES PTS this tap has read, in arrival order.
func (t *udpPTSTap) videoPTS() []int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	var pts []int64
	for _, observation := range t.media {
		if observation.Kind == "video" {
			pts = append(pts, int64(observation.PTS90k))
		}
	}
	return pts
}

// legOffset is one leg's realised offset from a reference leg, read from the
// PTS each tap saw, frame by frame.
type legOffset struct {
	frames   int
	mean     time.Duration
	min, max time.Duration
	distinct int // how many different per-frame offsets there were
}

// ladderOffset is a leg's realised offset from the reference leg, logged as the
// rig's own record of it. It is read from PTS and never from arrival: two
// ffmpeg processes started one after the other differ by the exec calls between
// them, tens of milliseconds, the size of the offsets this rig sets.
//
// Frames are paired by their number on each leg's own 25 fps lattice from its
// first PTS, which holds while offset and jitter stay under half a frame of
// each other and does not need either leg's tap to have seen every frame.
func (h *Harness) ladderOffset(reference, leg string, frame time.Duration) legOffset {
	h.t.Helper()
	ticks := func(n int64) time.Duration { return time.Duration(n) * time.Second / 90000 }
	number := func(pts []int64) map[int64]int64 {
		numbered := map[int64]int64{}
		for _, p := range pts {
			numbered[int64(math.Round(float64(ticks(p-pts[0]))/float64(frame)))] = p
		}
		return numbered
	}
	ref, other := h.taps[reference].videoPTS(), h.taps[leg].videoPTS()
	if len(ref) == 0 || len(other) == 0 {
		h.t.Fatalf("no video PTS on the %s tap (%d) or the %s tap (%d)", reference, len(ref), leg, len(other))
	}
	refFrames, otherFrames := number(ref), number(other)
	var result legOffset
	var sum time.Duration
	seen := map[time.Duration]bool{}
	for n, p := range otherFrames {
		r, ok := refFrames[n]
		if !ok {
			continue
		}
		d := ticks(p - r)
		if result.frames == 0 || d < result.min {
			result.min = d
		}
		if result.frames == 0 || d > result.max {
			result.max = d
		}
		seen[d] = true
		sum += d
		result.frames++
	}
	if result.frames == 0 {
		h.t.Fatalf("the %s and %s taps share no frame number", reference, leg)
	}
	result.mean = sum / time.Duration(result.frames)
	result.distinct = len(seen)
	h.t.Logf("ladder leg %s: realised offset %s from %s (per frame %s to %s, %d distinct) over %d frames, read from PTS",
		leg, result.mean, reference, result.min, result.max, result.distinct, result.frames)
	return result
}

// twoLegLadderDocument is the ladder template's hi and lo inputs alone: two
// renditions, the audio on hi.
const twoLegLadderDocument = `listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
node: timingInvariants: true
channels: twoencoders: {
	inputs: {
		hi: {address: {transport: "udp", host: "127.0.0.1", port: @INPUT_HI_PORT@}, tracks: [{name: "v1080", kind: "video", bandwidth: 3000000}, {name: "a-main", kind: "audio", bandwidth: 128000, language: "en"}]}
		lo: {address: {transport: "udp", host: "127.0.0.1", port: @INPUT_LO_PORT@}, tracks: [{name: "v540", kind: "video", bandwidth: 900000}]}
	}
	segmentDuration: "2s"
	chunkDuration: "500ms"
	window: "20s"
	startPolicy: "strict"
}
`

// TestTwoEncoderLadderLegsKeepTheirOwnOffset is dev-1255: the rig starts two
// encoders into one channel, the lo leg 30 ms late, each jittering ±1 ms on its
// own seed, and each leg's realised offset is read back from what it stamped.
// Late and not early, dev-1104's shape: an early leg's IDR lands in the position
// before its boundary.
//
// The legs' senders start together, and lo reaches the node only once the
// channel has placed hi's video (startLadderHiThenLo). With nothing held, the
// exec race let lo's IDR arrive first in four of six runs;
// a channel anchored on the first IDR it saw then left hi 30 ms early on lo's
// map, past half a frame, and lost every hi position (dev-1390). It now anchors on
// ReferenceVideo's IDR, v1080's here, when that arrives within a segment of the
// first (TestALadderAnchorsOnItsReferenceLegWhicheverArrivesFirst); the
// staggered arrival is kept, so this lane's anchor does not rest on that rule.
// Both legs stamp from their own start, so lo's held arrival moves its arrival
// and not its PTS against hi's: the map and the offset read back are as if
// started together. So the teardown sweep holds the node to losing nothing on
// either leg.
//
// The offset holds to its jitter: every frame within ±2 ms of 30 ms (each leg
// ±1), and the mean within half a millisecond, where 250 frames put the
// standard error of two independent ±1 ms draws near 0.07 ms. And the jitter is
// the legs' own: with one seed the per-frame offset would be one value, and two
// independent draws make up to five.
func TestTwoEncoderLadderLegsKeepTheirOwnOffset(t *testing.T) {
	t.Parallel()
	const (
		offset = 30 * time.Millisecond
		jitter = 1
		frame  = 40 * time.Millisecond
		frames = 250
	)
	h := newHarnessFromBody(t, "twoencoders", []byte(twoLegLadderDocument), feedChoice{coldStart: true})
	h.startLadderHiThenLo(ladderLeg{input: "hi", size: "640x360", audio: true, jitter: jitter, seed: 1255},
		ladderLeg{input: "lo", size: "320x180", offset: offset, jitter: jitter, seed: 1104})
	waitForLiveChannel(t, h, "twoencoders", "v1080", "v540", "a-main")
	h.WaitFor(frames*frame+10*time.Second, fmt.Sprintf("%d frames through both taps", frames), func() (bool, string, error) {
		hi, lo := len(h.taps["hi"].videoPTS()), len(h.taps["lo"].videoPTS())
		return hi >= frames && lo >= frames, fmt.Sprintf("hi=%d lo=%d", hi, lo), nil
	})
	if hi, okHi := h.taps["hi"].returnedAt(); okHi {
		if lo, okLo := h.taps["lo"].returnedAt(); okLo {
			t.Logf("the legs' first datagrams arrived %s apart, lo's hold, which the offset is not read from", lo.Sub(hi))
		}
	}

	realised := h.ladderOffset("hi", "lo", frame)
	spread := 2 * jitter * time.Millisecond
	if realised.frames < frames-10 {
		t.Errorf("only %d frames paired across the legs, want about %d", realised.frames, frames)
	}
	if realised.min < offset-spread || realised.max > offset+spread {
		t.Errorf("the lo leg's per-frame offset ran %s to %s, want %s ± %s", realised.min, realised.max, offset, spread)
	}
	if d := realised.mean - offset; d < -time.Millisecond/2 || d > time.Millisecond/2 {
		t.Errorf("the lo leg's mean offset is %s, want %s within 0.5 ms", realised.mean, offset)
	}
	if realised.distinct < 3 {
		t.Errorf("the lo leg's per-frame offset took %d values: the legs did not jitter independently", realised.distinct)
	}
}
