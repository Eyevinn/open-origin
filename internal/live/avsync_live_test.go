//go:build live

package live

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

// A/V sync through the CMAF-Ingest door, read off the node's own segments
// (#739, #828): every row holds decision (b') on #738, a skew below avsyncBound.
// A door that ignores the AAC priming edit list plays the audio one frame late.
// Live tag only; it needs ffmpeg and cmafposter.

// A/V sync through the CMAF-Ingest door (#739, #828).
//
// ffmpeg encodes a source that flashes white and beeps at 1 kHz, both for 40
// ms, at t mod 2 = 1 s; cmafposter replays it into a node; the lane reads the
// node's own segments and compares each beep's onset with its flash.
//
// **The readout takes its times off the boxes, never off ffmpeg's
// timestamps.** A picture presents at tfdt + its sample durations + its signed
// trun v1 composition offset, which is how a player's MSE reads the node's
// output (TIME-3), and an AAC sample at its decode time. ffmpeg decodes, and is
// trusted only for what it decodes: the pictures in presentation order and the
// PCM in order. Its timestamps are not usable here: its mov demuxer adds the
// most negative composition offset to every video PTS and nothing to audio,
// so the recorder #739 was measured with (HLS, `-c copy`, mkv) read every
// B-frame stream one frame early on both anchors, and the source fixture, whose
// offsets are non-negative, through it at 0.
//
// **What it asserts is decision (b′) on #738**: |A−V| < 5 ms over the rows of
// the probe that decision was taken on (3decac6e): every video timescale the
// probe fed, 48 and 44.1 kHz audio, both anchors, with and without B-frames.
// ffmpeg's AAC encoder starts every track with a priming frame and an audio
// edit list that skips it, so a door that ignores that edit list plays the
// audio one AAC frame late: +21.3 ms at 48 kHz, +23.2 ms at 44.1 kHz. 5 ms is
// below the smallest of those by a factor of four, and above the readout's own
// quantum, a PCM sample, by two orders of magnitude.
const avsyncBound = 5 * time.Millisecond

// avsyncPositions is how many positions a row reads: one flash and one beep
// each, and enough that a beep cut by the window's edge leaves pairs to compare.
const avsyncPositions = 4

// avsyncFlashPeriod is how often the source flashes and beeps. A quarter of
// it is the readout's window: a beep pairs with the flash it lies within that
// of, and a beep is a new one after that much silence. Any skew past it is
// already far past the bound, and fails as too few pairs.
const avsyncFlashPeriod = 2 * time.Second

// avsyncRow is one encode of the source: what ffmpeg is told, and the WARN
// lines the node says about it on purpose.
type avsyncRow struct {
	name       string
	bframes    bool
	timescale  int // the video track's; 0 is the dash muxer's own, 12800 at 25 fps
	sampleRate int
	warnings   []quietDeclaration
}

// avsync44100 is what a 44.1 kHz track makes the node say, and neither is
// what this lane is about.
var avsync44100 = []quietDeclaration{
	{match: "slate: no filler for this track", reason: "44.1 kHz AAC has no slate, decided on #738 " +
		"((b′), not (c)); this lane reads positions published after LIVE"},
	{match: "do not convert exactly into the delivered timescale", reason: "1024 samples at 44.1 kHz " +
		"are not a whole number of 90 kHz ticks; the residue is below a tick, far inside the bound"},
}

// TestACMAFIngestChannelWithBFramesKeepsItsAVSync is the lane: each anchor fed
// the probe's encodes, one node per row.
func TestACMAFIngestChannelWithBFramesKeepsItsAVSync(t *testing.T) {
	t.Parallel()

	v90000 := []avsyncRow{
		{name: "v90000", timescale: 90000, sampleRate: 48000},
		{name: "v90000-bframes", bframes: true, timescale: 90000, sampleRate: 48000},
	}
	for _, anchor := range []struct {
		name, template, wallclock string
		rows                      []avsyncRow
	}{
		{"inherited", "cmaf-ingest-anchored", "-wallclock", slices.Concat(v90000, []avsyncRow{
			{name: "default", sampleRate: 48000},
			{name: "v1000", timescale: 1000, sampleRate: 48000},
			{name: "v30000", timescale: 30000, sampleRate: 48000},
			{name: "v240000", timescale: 240000, sampleRate: 48000},
			{name: "a44100", sampleRate: 44100, warnings: avsync44100},
		})},
		{"arrival", "cmaf-ingest", "", v90000},
	} {
		t.Run(anchor.name, func(t *testing.T) {
			t.Parallel()
			for _, row := range anchor.rows {
				t.Run(row.name, func(t *testing.T) {
					t.Parallel()
					feed := []string{"-fixture", encodeAVSyncFixture(t, row)}
					if anchor.wallclock != "" {
						feed = append(feed, anchor.wallclock)
					}
					skew := measureAVSkew(t, anchor.template, feed, row.warnings)
					t.Logf("%s %s: audio - video = %v", anchor.name, row.name, skew)
					if skew.Abs() >= avsyncBound {
						t.Errorf("on the %s anchor, %s plays its audio %v against its video, past "+
							"the %v of decision (b′) on #738", anchor.name, row.name, skew, avsyncBound)
					}
				})
			}
		})
	}
}

// encodeAVSyncFixture writes the flash-and-beep source as ffmpeg's dash muxer
// does, one directory per track as cmafposter reads it: libx264 at 25 fps with
// an IDR every two seconds, video counted in the row's timescale, AAC at the
// row's sample rate. With B-frames, the muxer gives the IDR a composition
// offset of two pictures and the video track an edit list of the same, which
// is the stream #739 is about; every row's AAC track carries an edit list of
// its priming frame, which is #828's. 60 s, so cmafposter's loop, which
// carries each track's decode time forward and so adds an AAC frame's overhang
// a loop, never falls inside a row's readout.
func encodeAVSyncFixture(t *testing.T, row avsyncRow) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "fixture")
	for _, track := range []string{"stream0", "stream1"} {
		if err := os.MkdirAll(filepath.Join(dir, track), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bf := "0"
	if row.bframes {
		bf = "2"
	}
	period := int(avsyncFlashPeriod.Seconds())
	beep := fmt.Sprintf("if(between(mod(t,%d),1,1.04),0.8*sin(2*PI*1000*t),0)", period)
	args := []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=black:size=640x360:rate=25:duration=60," +
			fmt.Sprintf("drawbox=c=white:t=fill:enable='between(mod(t,%d),1,1.039)'", period),
		"-f", "lavfi", "-i", fmt.Sprintf("aevalsrc='%s|%s':s=%d:d=60", beep, beep, row.sampleRate),
		"-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-bf", bf, "-g", "50", "-keyint_min", "50", "-sc_threshold", "0",
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2"}
	if row.timescale != 0 {
		// -video_track_timescale on its own is ignored by the dash muxer (#738).
		args = append(args, "-format_options", fmt.Sprintf("video_track_timescale=%d", row.timescale))
	}
	args = append(args,
		"-f", "dash", "-seg_duration", "2", "-use_template", "1", "-use_timeline", "0",
		"-init_seg_name", "stream$RepresentationID$/init.cmf",
		"-media_seg_name", "stream$RepresentationID$/$Number%04d$.cmf",
		filepath.Join(dir, "manifest.mpd"))
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("encoding the A/V-sync fixture: %v\n%s", err, out)
	}
	return dir
}

// measureAVSkew starts a node on template, declares warnings, feeds it, and
// returns the beep's onset less its flash over the first positions published
// after LIVE.
func measureAVSkew(t *testing.T, template string, feed []string, warnings []quietDeclaration) time.Duration {
	t.Helper()
	h := newHarness(t, template)
	for _, warning := range warnings {
		h.expectsWarning(warning.match, warning.reason)
	}
	h.startCMAFIngestFeed(feed...)
	waitForLiveChannel(t, h, identityChannel, identityTracks...)

	// Positions published after LIVE, so none is a cold start's slate.
	var after int64
	if positions, _, err := mediaPositions(h, "stream0"); err == nil && len(positions) > 0 {
		after = positions[len(positions)-1].Number
	}
	var video, audio []Position
	h.WaitFor(40*time.Second, fmt.Sprintf("%d positions on both tracks published after LIVE", avsyncPositions),
		func() (bool, string, error) {
			videoPositions, body, err := mediaPositions(h, "stream0")
			if err != nil {
				return false, body, err
			}
			audioPositions, audioBody, err := mediaPositions(h, "stream1")
			if err != nil {
				return false, audioBody, err
			}
			byNumber := map[int64]Position{}
			for _, position := range audioPositions {
				if !position.Gap {
					byNumber[position.Number] = position
				}
			}
			video, audio = nil, nil
			for _, position := range videoPositions {
				if a, ok := byNumber[position.Number]; ok && !position.Gap && position.Number > after {
					video, audio = append(video, position), append(audio, a)
				}
			}
			return len(video) >= avsyncPositions, body + audioBody, nil
		})
	video, audio = video[:avsyncPositions], audio[:avsyncPositions]

	videoFile, videoTimescale := fetchTrack(t, h, video)
	flashes, frame := readFlashes(t, videoFile, videoTimescale)
	audioFile, audioTimescale := fetchTrack(t, h, audio)
	onsets := readBeepOnsets(t, audioFile, audioTimescale)
	var skews []time.Duration
	for _, flash := range flashes {
		for _, onset := range onsets {
			if d := onset - flash; d.Abs() < avsyncFlashPeriod/4 {
				skews = append(skews, d)
				break
			}
		}
	}
	t.Logf("flashes %v, beep onsets %v, audio - video %v", flashes, onsets, skews)
	if len(skews) < avsyncPositions-1 {
		t.Fatalf("%d flashes paired with a beep over %d positions, want at least %d: the readout "+
			"found flashes %v and beep onsets %v", len(skews), avsyncPositions, avsyncPositions-1,
			flashes, onsets)
	}
	slices.Sort(skews)
	if spread := skews[len(skews)-1] - skews[0]; spread > frame/2 {
		t.Fatalf("audio - video %v is not flat: it spreads %v, past half a picture (%v)", skews, spread, frame/2)
	}
	return skews[len(skews)/2]
}

// readFlashes is when each flash presents, read off the node's video segments:
// the decoder hands the pictures over in presentation order, and the k-th of
// them is the sample with the k-th smallest tfdt + durations + signed offset.
func readFlashes(t *testing.T, file []byte, timescale uint32) ([]time.Duration, time.Duration) {
	t.Helper()
	var presentations []int64
	var frame time.Duration
	for _, sample := range trackSamples(t, file) {
		presentations = append(presentations, sample.PresentationTime())
		frame = time.Duration(int64(sample.Dur) * int64(time.Second) / int64(timescale))
	}
	slices.Sort(presentations)

	const side = 16 // a 16x16 grey picture is enough to tell white from black
	pixels := decodeTrack(t, file, "-map", "0:v:0", "-fps_mode", "passthrough",
		"-vf", fmt.Sprintf("scale=%d:%d", side, side), "-pix_fmt", "gray", "-f", "rawvideo")
	if len(pixels) != len(presentations)*side*side {
		t.Fatalf("ffmpeg decoded %d pictures from %d samples", len(pixels)/(side*side), len(presentations))
	}
	var flashes []time.Duration
	white := false
	for k := range presentations {
		sum := 0
		for _, p := range pixels[k*side*side : (k+1)*side*side] {
			sum += int(p)
		}
		lit := sum/(side*side) > 128
		if lit && !white {
			flashes = append(flashes, tickDuration(presentations[k], timescale))
		}
		white = lit
	}
	return flashes, frame
}

// readBeepOnsets is when each beep starts, read off the node's audio segments:
// the decoded PCM in order, each sample timed from its AAC frame's decode time.
// A frame's PCM samples share its duration evenly, as the node keeps AAC in its
// own timescale (TIME-2: 48 kHz) whatever the track's sample rate, so a 44.1
// kHz frame of 1024 samples lasts 1114.56 ticks.
func readBeepOnsets(t *testing.T, file []byte, timescale uint32) []time.Duration {
	t.Helper()
	samples := trackSamples(t, file)
	raw := decodeTrack(t, file, "-map", "0:a:0", "-ac", "1", "-c:a", "pcm_s16le", "-f", "s16le")
	perFrame := len(raw) / 2 / len(samples)
	if perFrame*len(samples)*2 != len(raw) {
		t.Fatalf("ffmpeg decoded %d PCM samples from %d AAC frames, not a whole number per frame",
			len(raw)/2, len(samples))
	}
	var starts []time.Duration // each decoded PCM sample's time
	fine := timescale * uint32(perFrame)
	for _, sample := range samples {
		for i := range int64(perFrame) {
			starts = append(starts, tickDuration(int64(sample.DecodeTime)*int64(perFrame)+i*int64(sample.Dur), fine))
		}
	}
	const loud = 0.25 * 32768 // the beep is 0.8 of full scale; silence is 0
	var onsets []time.Duration
	var last time.Duration
	for i, at := range starts {
		if v := int16(binary.LittleEndian.Uint16(raw[2*i:])); float64(v) > loud || float64(v) < -loud {
			if len(onsets) == 0 || at-last >= avsyncFlashPeriod/4 {
				onsets = append(onsets, at)
			}
			last = at
		}
	}
	return onsets
}

// fetchTrack is positions' header and segments, one after another as a
// fragmented MP4 file, and the track's timescale.
func fetchTrack(t *testing.T, h *Harness, positions []Position) ([]byte, uint32) {
	t.Helper()
	var file bytes.Buffer
	for i, position := range positions {
		if position.Init != positions[0].Init {
			t.Fatalf("positions %d and %d are under different headers (%s, %s)",
				positions[0].Number, position.Number, positions[0].Init, position.Init)
		}
		if i == 0 {
			body, ok := fetchSegment(t, h, position.Init)
			if !ok {
				t.Fatalf("the header %s is gone", position.Init)
			}
			file.Write(body)
		}
		body, ok := fetchSegment(t, h, position.URI)
		if !ok {
			t.Fatalf("position %d (%s) is gone", position.Number, position.URI)
		}
		file.Write(body)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(file.Bytes()))
	if err != nil || parsed.Init == nil {
		t.Fatalf("the fetched track does not parse with its header: %v", err)
	}
	return file.Bytes(), parsed.Init.Moov.Trak.Mdia.Mdhd.Timescale
}

// trackSamples is every sample of a fetched track, in decode order.
func trackSamples(t *testing.T, file []byte) []mp4.FullSample {
	t.Helper()
	parsed, err := mp4.DecodeFile(bytes.NewReader(file))
	if err != nil {
		t.Fatalf("parsing the fetched track: %v", err)
	}
	var samples []mp4.FullSample
	for _, segment := range parsed.Segments {
		for _, fragment := range segment.Fragments {
			got, err := fragment.GetFullSamples(nil)
			if err != nil {
				t.Fatalf("reading a fragment's samples: %v", err)
			}
			samples = append(samples, got...)
		}
	}
	return samples
}

// decodeTrack runs ffmpeg over a fetched track and returns what it writes.
func decodeTrack(t *testing.T, file []byte, output ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "track.mp4")
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-hide_banner", "-loglevel", "error", "-i", path}, output...)
	command := exec.Command("ffmpeg", append(args, "-")...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	out, err := command.Output()
	if err != nil {
		t.Fatalf("decoding a fetched track: %v\n%s", err, stderr.String())
	}
	return out
}

// tickDuration is a count of the timescale as a duration, exact for the epoch-sized
// times the node's grid writes: whole seconds and the remainder are converted
// apart.
func tickDuration(n int64, timescale uint32) time.Duration {
	ts := int64(timescale)
	return time.Duration(n/ts)*time.Second + time.Duration(n%ts*int64(time.Second)/ts)
}
