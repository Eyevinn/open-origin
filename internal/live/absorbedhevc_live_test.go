//go:build live

package live

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// This file is dev-377's lane, dev-373's HEVC half: libx265 restarted mid-channel
// with one option changed.
//
// internal/demux strips the VPS, SPS and PPS out of every HEVC sample, so over
// a transport stream a decoder has only the init's sets, and over eRTMP and
// CMAF-Ingest it has only those too unless the encoder repeats its headers in
// band. libx265 restarted with sao=1 describes the same init as the encode it
// replaced (hvc1.1.6.L63.90, 640x360, 4:2:0 8-bit, the same VUI colour), so its
// epoch used to be absorbed, and every position after the restart was decoded
// against an SPS whose sample_adaptive_offset_enabled_flag was 0 for slices
// coded with it 1. Measured before the fix on every transport and every sender
// below: `absorbed` = 1, one Configuration, and every position of the second
// encode broken, 6 to 9 of 16 or 17 served positions a cell
// (measured for dev-377).
//
// Now such a restart is adopted: one Configuration boundary, and an init with
// the encoder's own sets. A bitrate-only restart, whose sets differ in the
// VUI's HRD alone, stays absorbed, and the lane runs one first so that a rule
// which adopted everything would be red here too.
//
// # The three encodes
//
//   - hrd800: vbv-maxrate=800, vbv-bufsize=1600, hrd=1;
//   - hrd1200: the same at 1200/2400, a bitrate-only change;
//   - sao: hrd1200 plus sao=1, a slice-parsing change.
//
// Each is libx265 as encoder_test.go's set runs it, with repeat-headers=0, so
// that the binding doors carry the sets in the hvcC and in no sample: with
// repeat-headers=1 an eRTMP publish keeps them in every IRAP and the absorbed
// epoch decodes anyway (measured: 0 of 15 broken). The transport stream copies
// get the sets back in every IRAP from ffmpeg's hevc_mp4toannexb, which is what
// an encoder writing a transport stream does, and the demux strips them again.
//
// # Senders
//
// Every sender that can replay a file through the door, on the colour lane's
// rule (replaySenders): ffmpeg on all four doors, GStreamer and tsduck over UDP
// and SRT, and test/tsfeed over UDP. A restart is the sender stopped and
// started again on the next encode. senderCannot names every other cell.

// hevcRestartSeconds is how long each encode lasts: longer than a cell spends
// on it, so that no sender reaches the end of its file inside one.
const hevcRestartSeconds = 60

// hevcRestartEpoch is one encode of the lane: its name, the x265 options it
// adds, and whether the restart onto it opens a Configuration.
type hevcRestartEpoch struct {
	name, params string
	adopted      bool
}

var hevcRestartEpochs = []hevcRestartEpoch{
	{name: "hrd800", params: "vbv-maxrate=800:vbv-bufsize=1600:hrd=1"},
	{name: "hrd1200", params: "vbv-maxrate=1200:vbv-bufsize=2400:hrd=1"},
	{name: "sao", params: "vbv-maxrate=1200:vbv-bufsize=2400:hrd=1:sao=1", adopted: true},
}

// TestAnHEVCEncoderRestartedWithOtherSlicesDecodesFromItsOwnInit is dev-377.
func TestAnHEVCEncoderRestartedWithOtherSlicesDecodesFromItsOwnInit(t *testing.T) {
	t.Parallel()
	senders, err := replaySenders(os.Getenv(sendersVar))
	if err != nil {
		t.Fatal(err)
	}
	files := hevcRestartFiles(t, t.TempDir())
	for _, transport := range []string{"udp", "srt", "ertmp", "cmaf-ingest"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			cell := cellShape{transport: transport, framing: "ts", replaysCapture: true, hevc: true}
			for _, sender := range senders {
				t.Run(sender, func(t *testing.T) {
					t.Parallel()
					if reason := senderCannot(sender, cell); reason != "" {
						t.Skipf("impossible cell: %s", reason)
					}
					version, missing := replaySenderStatus(sender)
					if missing != "" {
						t.Skipf("%s is not available here: %s", sender, missing)
					}
					t.Logf("sender: %s", version)
					assertHEVCRestarts(t, transport, sender+" "+version, files)
				})
			}
		})
	}
}

// assertHEVCRestarts is one cell: a node on transport, and sender replaying the
// three encodes into it one after the other.
func assertHEVCRestarts(t *testing.T, transport, sender string, files map[string]string) {
	r := startMatrix(t, scenarioSpec{Transport: transport, Window: "1m"}, strings.Fields(sender)[0])
	r.sender = sender
	r.declareOutageNoise()
	r.expectsFillerReturnDiscards(boundedByEvents, "the restart goes to filler, and the restarted encoder's media for the filled positions "+
		"is dropped: 144 to 459 units in the run that first counted it")
	r.expectsTruncationDiscards(boundedByEvents, "the restarted encoder's first IDR can land inside the position its predecessor left "+
		"open: 50 units on SRT in the run that first counted it")
	r.expectsReanchors("ladder", 1, "encoder restart", requiredAtEvents, "the restarted encoder begins a timeline of its "+
		"own: one re-anchor in every arm of the four archived runs (dev-1674)")
	r.expectsReanchorDiscards(boundedByEvents, "each restart is re-anchored, and the units of the new session that no Interval can "+
		"place, ahead of its first IDR or below its boundary, are discarded: 2 units an arm in the "+
		"run that first counted it (dev-645)")
	tracks := r.tracks()

	configurations := 0
	for i, epoch := range hevcRestartEpochs {
		if i > 0 {
			r.stopFeed()
			waitForFillerState(t, r.Harness)
		}
		r.waitForDoor()
		feed, marker := r.launchReplay(files, epoch.name)
		r.feed = feed
		r.WaitFor(30*time.Second, fmt.Sprintf("%s replaying %s over %s", r.sender, epoch.name, transport),
			func() (bool, string, error) {
				log := processText(feed)
				return strings.Contains(log, marker), log, nil
			})
		waitForLive(t, r.Harness, tracks...)
		// Three whole positions of the encode's own media, counted from the
		// one after the position the channel went LIVE on it in: that one
		// can still open on slate.
		joined := int64(-1)
		if positions, _, err := mediaPositions(r.Harness, r.video); err == nil && len(positions) > 0 {
			joined = positions[len(positions)-1].Number
		}
		var own []Position
		r.WaitFor(30*time.Second, fmt.Sprintf("three positions of %s after position %d", epoch.name, joined+1),
			func() (bool, string, error) {
				positions, playlist, err := mediaPositions(r.Harness, r.video)
				if err != nil {
					return false, playlist, err
				}
				own = own[:0]
				for _, position := range positions {
					if position.Number > joined+1 && !position.Gap {
						own = append(own, position)
					}
				}
				return len(own) >= 3, playlist, nil
			})
		for _, position := range own[:3] {
			if complaint := decodeServed(t, r.Harness, "ffmpeg", position); complaint != "" {
				t.Errorf("ffmpeg decoding %s's position %d from its init (%s) complained — its frames were "+
					"decoded against parameter sets they were not coded for (dev-377):\n%s",
					epoch.name, position.Number, position.Init, firstLines(complaint, 12))
				continue
			}
			t.Logf("%s: position %d decoded cleanly from %s", epoch.name, position.Number, position.Init)
		}
		if i == 0 || epoch.adopted {
			configurations++
		}
	}

	for outcome, want := range map[string]float64{"absorbed": 1, "adopted": 1} {
		name := fmt.Sprintf(`open_origin_format_adoptions_total{channel="ladder",outcome=%q,track=%q}`, outcome, r.video)
		if value, present, body, err := r.metric(name); err != nil || !present || value != want {
			t.Errorf("%s = %v (present=%t, err=%v), want %v: the bitrate-only restart is absorbed and the "+
				"sao=1 one adopted (dev-377)\n%s", name, value, present, err, want, body)
		}
	}
	if opened := recordsOfType(timelineRecords(t, r.Harness), "configuration.opened"); len(opened) != configurations {
		t.Errorf("%d Configurations opened, want %d: the first encode's and the sao=1 restart's (dev-377)",
			len(opened), configurations)
	}

	dir := r.persistReport("absorbed-hevc-"+transport, map[string]any{"sender": sender})
	t.Logf("%s over %s: three encodes, %d Configurations; evidence in %s", sender, transport, configurations, dir)
	r.Close()
}

// hevcRestartFiles encodes the lane's three encodes once, each as Matroska for
// the binding doors and as a transport stream at tsfeed's mux rate for the
// rest, with a mono AAC sine for matrixFeed's reason (dev-77).
func hevcRestartFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, epoch := range hevcRestartEpochs {
		mkv := filepath.Join(dir, epoch.name+".mkv")
		ts := filepath.Join(dir, epoch.name+".ts")
		for _, args := range [][]string{
			{"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
				"-t", fmt.Sprint(hevcRestartSeconds), "-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p",
				"-c:v", encoderX265, "-preset", "ultrafast", "-tune", "zerolatency", "-g", "50",
				"-x265-params", "min-keyint=50:scenecut=0:open-gop=0:repeat-headers=0:weightp=0:" + epoch.params,
				"-c:a", "aac", "-b:a", "96k", "-ac", "1", mkv},
			{"-i", mkv, "-map", "0", "-c", "copy", "-f", "mpegts", "-muxrate", fmt.Sprint(colourReplayMuxRate),
				"-pcr_period", "20", "-pat_period", "0.1", "-mpegts_flags", "+resend_headers", ts},
		} {
			command := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
			if log, err := command.CombinedOutput(); err != nil {
				t.Fatalf("encoding %s: %v\n%s", epoch.name, err, log)
			}
		}
		files[epoch.name+".mkv"], files[epoch.name+".ts"] = mkv, ts
	}
	return files
}

// launchReplay starts the arm's sender on one encode and returns at once, with
// the line it prints once it is sending. The UDP arm feeds the relay port, for
// feedArgs's reason.
func (r *matrixRun) launchReplay(files map[string]string, epoch string) (*Process, string) {
	r.t.Helper()
	ts := files[epoch+".ts"]
	relay := fmt.Sprintf("127.0.0.1:%d", r.ports.RelayHi)
	srt := fmt.Sprintf("127.0.0.1:%d", r.ports.SRT)
	name := r.sender + " " + epoch
	switch sender := strings.Fields(r.sender)[0]; {
	case sender == "gstreamer":
		sink := []string{"udpsink", "host=127.0.0.1", fmt.Sprintf("port=%d", r.ports.RelayHi), "sync=true"}
		if r.transport == "srt" {
			sink = []string{"srtsink", "uri=srt://" + srt + "?mode=caller", "streamid=" + matrixStreamID,
				"latency=120", "sync=true"}
		}
		return startProcess(r.t, name, "gst-launch-1.0", append([]string{"-e", "filesrc", "location=" + ts, "!",
			"tsparse", "set-timestamps=true", "alignment=7", "!"}, sink...)...), "Setting pipeline to PLAYING"
	case sender == "tsduck":
		out := []string{"-O", "ip", relay}
		if r.transport == "srt" {
			out = []string{"-O", "srt", "--caller", srt, "--streamid", matrixStreamID, "--latency", "120"}
		}
		return startProcess(r.t, name, "tsp", append([]string{"-I", "file", ts, "-P", "regulate",
			"-P", "pcrextract", "--pcr", "--log"}, out...)...), "pcrextract:"
	case sender == tsfeedSender:
		return startProcess(r.t, name, "python3", filepath.Join("..", "..", "test", "tsfeed", "tsfeed.py"),
			"--file", ts, "--host", "127.0.0.1", "--port", fmt.Sprint(r.ports.RelayHi),
			"--plan", fmt.Sprintf("clean:%d", hevcRestartSeconds)), "-> clean"
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-re"}
	switch r.transport {
	case "udp":
		args = append(args, "-i", ts, "-map", "0", "-c", "copy", "-f", "mpegts", "udp://"+relay+"?pkt_size=1316")
	case "srt":
		args = append(args, "-i", ts, "-map", "0", "-c", "copy", "-f", "mpegts",
			"srt://"+srt+"?mode=caller&latency=120000&streamid="+matrixStreamID+"&pkt_size=1316")
	case "ertmp":
		args = append(args, "-i", files[epoch+".mkv"], "-map", "0", "-c", "copy", "-f", "flv",
			fmt.Sprintf("rtmp://127.0.0.1:%d/%s/%s", r.ports.RTMP, matrixApp, rtmpLaneStreamKey))
	default:
		args = append(args, "-i", files[epoch+".mkv"], "-map", "0", "-c", "copy", "-tag:v", "hvc1",
			"-f", "dash", "-seg_duration", "2", "-use_template", "1", "-use_timeline", "0",
			"-method", "POST", "-streaming", "1", "-http_persistent", "1",
			"-init_seg_name", "stream$RepresentationID$/init.cmf",
			"-media_seg_name", "stream$RepresentationID$/$Number%04d$.cmf",
			fmt.Sprintf("http://127.0.0.1:%d%s/manifest.mpd", r.ports.CMAFIngest, matrixIngestPath))
	}
	return startProcess(r.t, name, "ffmpeg", append(args, "-progress", "pipe:1", "-nostats")...), "frame="
}
