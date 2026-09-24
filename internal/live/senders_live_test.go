//go:build live

package live

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The sender axis's live half: starting each sender on each transport, and
// running a scenario's cell once per sender a run asks for. senders_test.go
// has the table of impossible cells and why; this file only obeys it.

// senderFeedsVar names the directory holding the transport streams tsduck
// paces, which `make live-senders` generates with ffmpeg before the run.
//
// They are generated rather than committed, and long rather than looped: a
// looped 4–6 s capture rewinds its timestamps on every lap, which is an encoder
// restart every few seconds rather than a healthy feed. Ten minutes outlasts
// every cell in the matrix.
const senderFeedsVar = "LIVE_SENDER_FEEDS"

// senderFeed is the generated file for a feed's coded size.
func senderFeed(size string) string {
	return filepath.Join(os.Getenv(senderFeedsVar), "feed-"+size+".ts")
}

// gstreamerElements is every element a GStreamer cell's pipelines use. One of
// them missing is a skip that names it, not a pipeline that fails to link.
var gstreamerElements = []string{"videotestsrc", "audiotestsrc", "x264enc", "h264parse", "voaacenc",
	"aacparse", "audioconvert", "mpegtsmux", "udpsink", "rtpmp2tpay", "srtsink", "flvmux", "rtmp2sink"}

// senderStatus is what a run learned, once, about a sender on this machine.
type senderStatus struct {
	once    sync.Once
	missing string // why the sender cannot run here, or ""
	version string
}

var senderStatuses = map[string]*senderStatus{"ffmpeg": {}, "gstreamer": {}, "tsduck": {}, bframeSender: {}}

// probeSender finds out whether a sender can run on this machine and which
// version it is, and writes the version into the run's report directory, so
// that no verdict from a cell exists without the sender that produced it.
func probeSender(name string) *senderStatus {
	s := senderStatuses[name]
	s.once.Do(func() {
		first := func(command string, args ...string) string {
			out, err := exec.Command(command, args...).CombinedOutput()
			if err != nil {
				return ""
			}
			return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
		}
		switch name {
		case "ffmpeg":
			s.version = first("ffmpeg", "-version")
		case bframeSender:
			if !ffmpegEncoders()[encoderX264] {
				s.missing = "this ffmpeg has no libx264"
				return
			}
			s.version = first("ffmpeg", "-version")
		case "gstreamer":
			if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
				s.missing = "gst-launch-1.0 is not on PATH"
				return
			}
			for _, element := range gstreamerElements {
				if exec.Command("gst-inspect-1.0", element).Run() != nil {
					s.missing = "GStreamer has no " + element + " element"
					return
				}
			}
			out, _ := exec.Command("gst-launch-1.0", "--version").Output()
			s.version = strings.Join(strings.Fields(strings.ReplaceAll(string(out), "\n", " ")), " ")
		case "tsduck":
			if _, err := exec.LookPath("tsp"); err != nil {
				s.missing = "tsp is not on PATH"
				return
			}
			for _, plugin := range [][]string{{"-P", "regulate"}, {"-O", "ip"}, {"-O", "srt"}} {
				if exec.Command("tsp", append(plugin, "--help")...).Run() != nil {
					s.missing = "tsduck has no " + strings.Join(plugin, " ") + " plugin"
					return
				}
			}
			for _, size := range []string{defaultMatrixFeed().size, coldStartMatrixFeed().size} {
				if _, err := os.Stat(senderFeed(size)); err != nil {
					s.missing = fmt.Sprintf("tsduck's feed %s is absent; `make live-senders` generates it",
						senderFeed(size))
					return
				}
			}
			s.version = first("tsp", "--version")
		}
		if root := os.Getenv("LIVE_REPORT_DIR"); root != "" && s.version != "" {
			if f, err := os.OpenFile(filepath.Join(root, "sender-versions.txt"),
				os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				fmt.Fprintf(f, "%s\t%s\t%s\n", time.Now().UTC().Format(time.RFC3339), name, s.version)
				_ = f.Close()
			}
		}
	})
	return s
}

// forEachSender runs one cell of a scenario once per sender the run asks for,
// as a subtest named for the sender.
//
// A sender that cannot carry the cell is a skip that says why, from
// senderCannot's table, so the impossible cells are in the run's own output
// rather than only in a comment; one that is not installed is a skip that
// names what is missing. repeats > 1 runs the cell that many times, as
// run-01…, for the occasional findings senderRepeatsVar is there for.
//
// A chunked CMAF-Ingest arm is fed by hack/cmafposter, which is this suite's
// own poster and not an encoder on the axis, so it runs once under that name.
func forEachSender(t *testing.T, cell cellShape, chunked bool, repeats int, body func(t *testing.T, sender string)) {
	t.Helper()
	senders, err := requestedSenders(os.Getenv(sendersVar))
	if err != nil {
		t.Fatal(err)
	}
	if chunked {
		senders = []string{"cmafposter"}
	}
	for _, sender := range senders {
		t.Run(sender, func(t *testing.T) {
			if sender != "cmafposter" {
				if reason := senderCannot(sender, cell); reason != "" {
					t.Skipf("impossible cell: %s", reason)
				}
				status := probeSender(sender)
				if status.missing != "" {
					t.Skipf("%s is not available here: %s", sender, status.missing)
				}
				t.Logf("sender: %s", status.version)
			}
			if repeats <= 1 {
				body(t, sender)
				return
			}
			for run := 1; run <= repeats; run++ {
				t.Run(fmt.Sprintf("run-%02d", run), func(t *testing.T) { body(t, sender) })
			}
		})
	}
}

// runCell is one arm of a scenario's table as a parallel subtest named for the
// arm, run once per sender by forEachSender.
func runCell(t *testing.T, name string, cell cellShape, chunked bool, repeats int,
	body func(t *testing.T, sender string)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		t.Parallel()
		forEachSender(t, cell, chunked, repeats, body)
	})
}

// occasionalRepeats is senderRepeatsVar, read for the two scenarios whose
// findings are occasional.
func occasionalRepeats(t *testing.T) int {
	t.Helper()
	n, err := senderRepeats(os.Getenv(senderRepeatsVar))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// rtpPlacement pins where an RTP sender's numbering begins. Unset, every
// sender picks a random SSRC and a random first sequence number, which is what
// a restarted encoder does and what #294 was about; the restart scenario's
// placed arms set both so that the jump is chosen rather than sampled.
type rtpPlacement struct {
	ssrc     uint32
	sequence uint16
}

// startSender starts r.sender on r's transport and waits until it says it is
// sending: ffmpeg's -progress, GStreamer's pipeline reaching PLAYING, and the
// first PCR tsduck's pcrextract reports after pacing.
func (r *matrixRun) startSender(feed matrixFeed) {
	r.t.Helper()
	switch r.sender {
	case "gstreamer":
		r.feed = startProcess(r.t, "gstreamer "+r.wire(), "gst-launch-1.0", r.gstreamerArgs(feed)...)
		r.WaitFor(40*time.Second, r.wire()+" pipeline playing", func() (bool, string, error) {
			log := processText(r.feed)
			return strings.Contains(log, "Setting pipeline to PLAYING"), log, nil
		})
	case "tsduck":
		r.feed = startProcess(r.t, "tsduck "+r.wire(), "tsp", r.tsduckArgs(feed)...)
		r.WaitFor(40*time.Second, r.wire()+" tsduck pacing", func() (bool, string, error) {
			log := processText(r.feed)
			return strings.Contains(log, "pcrextract:"), log, nil
		})
	default:
		r.feed = startProcess(r.t, "ffmpeg "+r.transport, "ffmpeg", r.feedArgs(feed)...)
		r.WaitFor(40*time.Second, r.transport+" feed progress", func() (bool, string, error) {
			log := processText(r.feed)
			return strings.Contains(log, "frame="), log, nil
		})
	}
}

// gstreamerArgs is the GStreamer pipeline for one arm: the 2026-09-23 SRT
// pilot's, on every transport, with the arm's coded size.
//
// x264 with a key frame every fifty frames and no scene cuts, so a key frame
// lands on every segment boundary the grid declares, as ffmpeg's -g 50 does;
// one audio channel for matrixFeed's reason (#77). flvmux carries AVC and AAC
// only, which is the whole of what this GStreamer can send as RTMP: its eflvmux
// writes HEVC without the Enhanced RTMP extended header (#273).
func (r *matrixRun) gstreamerArgs(feed matrixFeed) []string {
	width, height, _ := strings.Cut(feed.size, "x")
	args := []string{"-e",
		"videotestsrc", "is-live=true", "pattern=smpte", "!",
		fmt.Sprintf("video/x-raw,width=%s,height=%s,framerate=%d/1,format=I420", width, height, feed.rate), "!",
		"x264enc", "speed-preset=ultrafast", "tune=zerolatency", "key-int-max=50", "bitrate=1500",
		"option-string=keyint_min=50:scenecut=0", "!",
		"video/x-h264,profile=constrained-baseline", "!", "h264parse", "config-interval=-1", "!", "queue", "!", "mux.",
		"audiotestsrc", "is-live=true", "wave=sine", "freq=1000", "!", "audio/x-raw,rate=48000,channels=1", "!",
		"audioconvert", "!", "voaacenc", "bitrate=128000", "!", "aacparse", "!", "queue", "!", "mux."}
	switch {
	case r.transport == "udp" && r.framing == "rtp":
		pay := []string{"rtpmp2tpay"}
		if feed.rtp != nil {
			pay = append(pay, fmt.Sprintf("seqnum-offset=%d", feed.rtp.sequence), fmt.Sprintf("ssrc=%d", feed.rtp.ssrc))
		}
		args = append(args, "mpegtsmux", "name=mux", "alignment=7", "!")
		args = append(args, pay...)
		return append(args, "!", "udpsink", "host=127.0.0.1", fmt.Sprintf("port=%d", r.ports.RelayHi))
	case r.transport == "udp":
		return append(args, "mpegtsmux", "name=mux", "alignment=7", "!",
			"udpsink", "host=127.0.0.1", fmt.Sprintf("port=%d", r.ports.RelayHi))
	case r.transport == "srt":
		args = append(args, "mpegtsmux", "name=mux", "alignment=7", "!",
			"srtsink", fmt.Sprintf("uri=srt://127.0.0.1:%d?mode=caller", r.ports.SRT),
			"streamid="+matrixStreamID, "latency=120", "auto-reconnect=false")
		if r.spec.Passphrase {
			args = append(args, "passphrase="+srtLanePassphrase, "pbkeylen=16")
		}
		return args
	default: // ertmp; senderCannot refuses CMAF-Ingest before this is reached
		return append(args, "flvmux", "name=mux", "streamable=true", "!", "rtmp2sink",
			fmt.Sprintf("location=rtmp://127.0.0.1:%d/%s/%s", r.ports.RTMP, matrixApp, rtmpLaneStreamKey))
	}
}

// tsduckArgs paces the generated feed of the arm's coded size onto the arm's
// transport. The UDP arms feed the relay port for feedArgs's reason.
func (r *matrixRun) tsduckArgs(feed matrixFeed) []string {
	args := []string{"-I", "file", senderFeed(feed.size)}
	// pcrextract after regulate logs each PCR as it is paced out, which is the
	// only line tsduck prints while it works and so its readiness signal.
	args = append(args, "-P", "regulate", "-P", "pcrextract", "--pcr", "--log")
	switch r.transport {
	case "udp":
		args = append(args, "-O", "ip", fmt.Sprintf("127.0.0.1:%d", r.ports.RelayHi))
		if r.framing == "rtp" {
			args = append(args, "--rtp")
			if feed.rtp != nil {
				args = append(args, "--start-sequence-number", fmt.Sprint(feed.rtp.sequence),
					"--ssrc-identifier", fmt.Sprint(feed.rtp.ssrc))
			}
		}
		return args
	default: // srt; senderCannot refuses the rest
		args = append(args, "-O", "srt", "--caller", fmt.Sprintf("127.0.0.1:%d", r.ports.SRT),
			"--streamid", matrixStreamID, "--latency", "120")
		if r.spec.Passphrase {
			args = append(args, "--passphrase", srtLanePassphrase, "--pbkeylen", "16")
		}
		return args
	}
}
