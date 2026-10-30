package live

import (
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The looping senders' capture (#1394, decision 34 on #1257).
//
// The lanes that replay internal/channel/testdata/capture.ts without end do it
// with ffmpeg's -stream_loop and -c copy, and -stream_loop offsets each lap by
// the longest stream's span. The capture's video spans 6.0 s, 150 frames from
// pts 127920, but its audio spans 283 AAC frames from 126000: one frame before
// the first picture and one that ends 1440 ticks after the last. So each lap
// was offset by the audio's 543360 ticks and its first IDR landed 3360 ticks,
// 37.33 ms, after the frame the video lattice puts there — a late step at every
// seam that no encoder sent, which the node judged as one.
//
// Audio and video cannot both continue exactly across one lap offset, since
// 6.0 s is 281.25 AAC frames. The video is the lattice positions are cut on, so
// the lap is the video's span: loopableCapture drops the audio frames that lie
// outside it. -stream_loop then offsets each lap by exactly the video's span,
// the video steps one frame at every seam, each lap keeps the capture's own
// A/V alignment, and the audio steps a quarter of a frame forward once a lap.
// Every coded picture and every remaining audio frame is the capture's, -c
// copy, the same bytes every lap.

// loopableCapture writes, under dir, capture.ts with the audio frames that lie
// outside its video's span dropped, and returns the path. It is what every
// sender that replays the capture with -stream_loop reads.
func loopableCapture(t *testing.T, dir string) string {
	t.Helper()
	capture := filepath.Join("..", "channel", "testdata", "capture.ts")
	packets := probePackets(t, capture)
	start, end := int64(math.MaxInt64), int64(math.MinInt64)
	for _, p := range packets {
		if p.video {
			start, end = min(start, p.pts), max(end, p.pts+p.duration)
		}
	}
	// n is the noise filter's count of the audio packets it has seen, which is
	// ffprobe's order of them: the same demuxer and parser split both. The
	// filter counts per stream, so this holds for capture.ts's one audio stream
	// and not for a capture with two.
	var drop []string
	n := 0
	for _, p := range packets {
		if p.video {
			continue
		}
		if p.pts < start || p.pts+p.duration > end {
			drop = append(drop, fmt.Sprintf(`eq(n\,%d)`, n))
		}
		n++
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", capture, "-map", "0", "-c", "copy"}
	if len(drop) > 0 {
		args = append(args, "-bsf:a", "noise=drop="+strings.Join(drop, "+"))
	}
	out := filepath.Join(dir, "capture-loop.ts")
	if log, err := exec.Command("ffmpeg", append(args, "-f", "mpegts", out)...).CombinedOutput(); err != nil {
		t.Fatalf("writing the loopable capture: %v\n%s", err, log)
	}
	return out
}

// probedPacket is one packet of a transport stream as ffprobe reads it, in
// 90 kHz ticks.
type probedPacket struct {
	video              bool
	pts, dts, duration int64
	key                bool
}

func probePackets(t *testing.T, path string) []probedPacket {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries",
		"packet=codec_type,pts,dts,duration,flags", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("probing %s: %v", path, err)
	}
	var packets []probedPacket
	for line := range strings.Lines(string(out)) {
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) < 5 || (fields[0] != "video" && fields[0] != "audio") {
			continue
		}
		var numbers [3]int64
		for i := range numbers {
			if numbers[i], err = strconv.ParseInt(fields[1+i], 10, 64); err != nil {
				t.Fatalf("probing %s: packet %q: %v", path, line, err)
			}
		}
		packets = append(packets, probedPacket{video: fields[0] == "video",
			pts: numbers[0], dts: numbers[1], duration: numbers[2], key: strings.HasPrefix(fields[4], "K")})
	}
	return packets
}

func TestTheLoopedCaptureStepsOneFrameAtEverySeam(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on the path: %v", tool, err)
		}
	}
	dir := t.TempDir()

	// Three laps, two seams, looped as the senders loop it less -re and the
	// endless count.
	const laps = 3
	looped := filepath.Join(dir, "looped.ts")
	if log, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-stream_loop", strconv.Itoa(laps-1), "-i", loopableCapture(t, dir),
		"-map", "0", "-c", "copy", "-f", "mpegts", looped).CombinedOutput(); err != nil {
		t.Fatalf("looping the capture: %v\n%s", err, log)
	}
	var video, audio []probedPacket
	for _, p := range probePackets(t, looped) {
		if p.video {
			video = append(video, p)
		} else {
			audio = append(audio, p)
		}
	}
	lap := 0
	for _, p := range probePackets(t, filepath.Join("..", "channel", "testdata", "capture.ts")) {
		if p.video {
			lap++
		}
	}
	if len(video) != laps*lap || len(audio) == 0 {
		t.Fatalf("%d laps of the capture's %d pictures came out as %d pictures and %d audio frames",
			laps, lap, len(video), len(audio))
	}

	// capture.ts has no B-frames, so presentation order is decode order and
	// both clocks step one frame.
	frame := video[0].duration
	for i := 1; i < len(video); i++ {
		if step, decode := video[i].pts-video[i-1].pts, video[i].dts-video[i-1].dts; step != frame || decode != frame {
			t.Errorf("picture %d (lap %d, pts %d) steps %d in pts and %d in dts, want one frame, %d",
				i, i/lap+1, video[i].pts, step, decode, frame)
		}
	}
	for seam := lap; seam < len(video); seam += lap {
		if !video[seam].key {
			t.Errorf("lap %d does not open on its IDR (pts %d)", seam/lap+1, video[seam].pts)
		}
	}
	// The audio neither overlaps itself nor leaves a gap the node could judge:
	// every step is a frame, or a frame and less than half of one at a seam.
	aac := audio[0].duration
	for i := 1; i < len(audio); i++ {
		if step := audio[i].pts - audio[i-1].pts; step < aac || step >= aac+aac/2 {
			t.Errorf("audio frame %d (pts %d) steps %d, want %d and less than half a frame more", i, audio[i].pts, step, aac)
		}
	}
}
