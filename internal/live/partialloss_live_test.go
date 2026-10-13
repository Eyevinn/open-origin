//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestOneOfTwoSRTInputsGoingAwayDegradesTheChannelAndFillsOnlyItsTracks is #349:
// a channel whose video and audio arrive on two SRT inputs loses only the audio
// input's connection.
//
// The closed connection is a SourceLost, and the node used to read it as a loss
// of the whole channel: the channel went FILLER at once and stayed there for
// the video's hysteresis, the video's open position was completed short and
// padded (`segment.concealed` on the video track, 5 runs of 9 on the player
// pass), and players showed the slate picture while the video input never
// stopped delivering. The schema's promise is per track — video present with
// audio gone fills audio only and reports DEGRADED — and this lane holds the
// node to it on the transport that makes the loss an event rather than a
// silence.
//
// Both feeders pace in real time, the audio one included: ffmpeg's -re is an
// input option, so it goes in front of the one lavfi input the audio feeder
// has (#351 is what an audio-only feeder does without it).
func TestOneOfTwoSRTInputsGoingAwayDegradesTheChannelAndFillsOnlyItsTracks(t *testing.T) {
	t.Parallel()
	h := newHarnessWith(t, "srt-two-input", feedChoice{door: "srt"})
	h.expectsFillerReturnDiscards(anyAmount, "the input that went away comes back into positions the fill wrote for its tracks: 94 "+
		"units in the run that first counted it")

	h.WaitFor(15*time.Second, "the node's srt door to name the address it bound", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, fmt.Sprintf("srt=127.0.0.1:%d", h.ports.SRT)), log, nil
	})
	url := func(streamID string) string {
		return fmt.Sprintf("srt://127.0.0.1:%d?mode=caller&latency=120000&streamid=%s&passphrase=%s&pkt_size=1316",
			h.ports.SRT, streamID, srtLanePassphrase)
	}
	video := append([]string{"-hide_banner", "-loglevel", "error",
		"-re", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-map", "0:v", "-pix_fmt", "yuv420p"},
		h.videoEncoder()...)
	h.feed = startProcess(t, "ffmpeg srt video", "ffmpeg", append(video,
		"-f", "mpegts", url("ladder/v"), "-progress", "pipe:1", "-nostats")...)
	startAudio := func() *Process {
		audio := startProcess(t, "ffmpeg srt audio", "ffmpeg", "-hide_banner", "-loglevel", "error",
			"-re", "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
			"-c:a", "aac", "-b:a", "96k", "-f", "mpegts", url("ladder/a"), "-progress", "pipe:1", "-nostats")
		h.WaitFor(20*time.Second, "audio feed progress", func() (bool, string, error) {
			log := processText(audio)
			return strings.Contains(log, "out_time="), log, nil
		})
		return audio
	}
	audio := startAudio()
	t.Cleanup(func() { stopProcess(audio) })
	waitForLive(t, h, "v1080", "a-main")

	// cutSRTFeed's three declarations, for its reasons: a killed SRT peer can
	// leave the demux half a PES packet, and the closed connection is the
	// SourceLost this lane is about.
	h.expectsCounterToMove("fluxpackr_dropped_units_total",
		"killing the SRT audio feeder can leave the demux half a PES packet: an SRT message boundary is not a PES one")
	h.expectsWarning("a transport packet on this input could not be demuxed",
		"the same half a PES packet, announced once per branch")
	h.expectsWarning("the input went away; rebinding",
		"the audio feeder's connection closes, and that SourceLost is this lane's subject")

	const filled = `fluxpackr_segments_filled_total{channel="ladder",track="a-main"}`
	cut := len(processText(h.node))
	stopProcess(audio)
	h.WaitFor(15*time.Second, "DEGRADED with the audio track filled", func() (bool, string, error) {
		body, err := h.metrics()
		text := string(body)
		return strings.Contains(text, `fluxpackr_channel_state{channel="ladder",state="DEGRADED"} 1`) &&
			ParseMetrics(body)[filled] >= 3, text, err
	})
	since := processText(h.node)[cut:]
	if !strings.Contains(since, "the input went away; rebinding") || !strings.Contains(since, "input=a") {
		t.Fatalf("the audio feeder was stopped and the node reported no loss of input a:\n%s", since)
	}
	for _, line := range strings.Split(since, "\n") {
		if strings.Contains(line, `\"state\":\"FILLER\"`) {
			t.Errorf("the audio input's loss put the channel in FILLER while its video kept arriving: %s", line)
		}
		if strings.Contains(line, "type=segment.concealed") && !strings.Contains(line, `\"track\":\"a-main\"`) {
			t.Errorf("the audio input's loss concealed a position of a track still delivering: %s", line)
		}
	}
	if body, err := h.metrics(); err != nil ||
		ParseMetrics(body)[`fluxpackr_segments_filled_total{channel="ladder",track="v1080"}`] != 0 {
		t.Errorf("the video track was filled while its input kept delivering (err=%v):\n%s", err, body)
	}

	// And it comes back within the hysteresis and a segment or two of slack,
	// which is the whole of what a real-time audio feeder costs a return.
	audio = startAudio()
	returned := time.Now()
	waitForLive(t, h, "v1080", "a-main")
	t.Logf("the audio input returned and the channel was LIVE %s later", time.Since(returned))
	h.Close()
}
