//go:build ffmpeg

// This file needs ffprobe on the path and is therefore behind a build tag, the
// way every ffmpeg-dependent test in this repository is (internal/live's
// scenarios are behind `live`). `make timecode-check` runs it; `make check` does
// not, and the hermetic half of the same claim — the SEI parsed back with mp4ff
// — runs in `go test` beside it in timecode_test.go.
//
// Both halves exist on purpose and neither replaces the other. The hermetic one
// is what a gate can run on any machine, and it proves this repository's writer
// and this repository's reader agree. This one proves something the hermetic one
// structurally cannot: that a tool nobody here wrote, reading the bytes as a
// decoder would, sees the same clock. GEN-6's consumer is a monitoring probe,
// and ffprobe is the closest thing to one that can be run in a test.

package slate

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/sei"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestFFprobeReadsTheTimeCodeOffAGeneratedSpan is GEN-6's acceptance criterion
// in the words the criterion uses: `ffprobe -show_entries frame_tags=timecode`
// on a generated HEVC segment reads the expected wall-clock values at 25, 50,
// 29.97 and 59.94 fps.
//
// The span is written as an annex-B elementary stream rather than packaged into
// fMP4, because what is under test is the SEI and not the container, and a raw
// stream removes every question about whether a box carried the timecode
// instead. The parameter sets lead it for the same reason the decode tests
// prepend them: an hvc1 sample deliberately carries none.
//
// What ffprobe prints is not the SEI's own fields but SMPTE 12M's rendering of
// them, and the two differ in two measured ways that this test asserts rather
// than works around. Both are properties of ffmpeg's rendering; mp4ff reads the
// SEI's fields back exactly, which is what the hermetic test checks.
//
//   - The semicolon that marks a drop-frame timecode is keyed on
//     cnt_dropped_flag and not on counting_type, so a 30000/1001 stream reads
//     `;` on the nine frames in every ten minutes where labels are actually
//     skipped and `:` on all the rest.
//   - SMPTE 12M's frames field is two BCD digits whose tens digit is two bits
//     wide, so it cannot state a frame above 39. ffmpeg's pair-counting branch
//     for rates above 30 is never taken here because ffprobe leaves the
//     decoder's framerate unset — measured: `-framerate 50` on the raw stream
//     and a 50/1 avg_frame_rate in an MP4 both change nothing — so at 50 and
//     59.94 fps the frames 40 to 59 read as 00 to 19. The hours, minutes and
//     seconds are exact at every rate.
func TestFFprobeReadsTheTimeCodeOffAGeneratedSpan(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skipf("ffprobe is not on the path: %v", err)
	}
	sets := synthesisedHEVC(t, 320, 176)

	for name, grid := range timecodeGrids {
		t.Run(name, func(t *testing.T) {
			target := timecodeTarget(sets, grid.rate, grid.segmentDuration)
			units, err := New(Options{}).Generate(target, api.SlateSpan{
				FirstSegment: grid.position, Segments: 1, Elapsed: time.Minute,
			})
			if err != nil {
				t.Fatalf("generating slate: %v", err)
			}

			stream := filepath.Join(t.TempDir(), "span.265")
			if err := os.WriteFile(stream, annexB(t, sets, units), 0o600); err != nil {
				t.Fatalf("writing the elementary stream: %v", err)
			}

			probe := exec.Command("ffprobe",
				"-hide_banner", "-v", "error",
				"-f", "hevc", "-i", stream,
				"-show_entries", "frame_tags=timecode",
				"-of", "default=nw=1:nk=1")
			var stderr bytes.Buffer
			probe.Stderr = &stderr
			out, err := probe.Output()
			if err != nil {
				t.Fatalf("ffprobe: %v: %s", err, stderr.String())
			}
			if stderr.Len() > 0 {
				// An empty stderr at -v error is part of the claim: a stream
				// that decodes with complaints is not one a probe read cleanly.
				t.Errorf("ffprobe wrote to stderr at -v error: %s", stderr.String())
			}

			read := strings.Fields(strings.TrimSpace(string(out)))
			if len(read) != len(units) {
				t.Fatalf("ffprobe read %d timecodes off %d frames", len(read), len(units))
			}
			for i, got := range read {
				clock := timeCodeOf(t, units[i].Payload)
				if want := smpte12M(clock); got != want {
					t.Fatalf("ffprobe reads frame %d as %s, and the SEI says %s (%s)",
						i, got, want, formatTimeCode(clock))
				}
			}
			t.Logf("%d/%d fps, grid position %d: ffprobe read %d timecodes, %s … %s",
				grid.rate.Num, grid.rate.Den, grid.position, len(read), read[0], read[len(read)-1])
		})
	}
}

// smpte12M is what ffmpeg prints for a clock timestamp: the SEI's hours,
// minutes and seconds verbatim, and its n_frames through the two BCD digits
// SMPTE ST 12-1 gives the frames field — a two-bit tens digit and a four-bit
// units digit, so 40 reads as 00 and 59 as 19.
//
// The masking is written out rather than hidden behind a helper because it is
// the finding: a probe cannot show a frame number above 39 in this tag, so a
// monitoring wall at 50 or 59.94 fps reads the second exactly and the frame
// within it only up to 39. Nothing about the stream is lost — the SEI carries
// the real n_frames, and the hermetic test reads it — and if this mattered to a
// deployment the answer would be a probe that reads the SEI rather than the tag.
func smpte12M(clock sei.ClockTS) string {
	separator := ":"
	if clock.CntDroppedFlag {
		separator = ";"
	}
	return fmt.Sprintf("%02d:%02d:%02d%s%d%d",
		clock.Hours, clock.Minutes, clock.Seconds, separator,
		(clock.NFrames/10)&0x3, clock.NFrames%10)
}

// annexB reframes an epoch and a span as the byte stream a raw HEVC file is:
// every parameter set and every NAL unit of every sample behind a start code.
//
// It walks the sample rather than calling mp4ff's ConvertSampleToByteStream,
// and that is a correctness requirement rather than a preference. That function
// overwrites the four-byte lengths **in place** (avc/annexb.go:166 at v0.56.0)
// and returns the same backing array, so calling it on a payload would edit the
// unit the generator handed out — every other unit of the span shares those
// bytes, api.SlateGenerator's contract says payloads are read-only, and the
// symptom here was a later reader finding a start code where a length should be.
func annexB(t *testing.T, sets api.ParamSets, units []api.MediaUnit) []byte {
	t.Helper()

	startCode := []byte{0, 0, 0, 1}
	var stream bytes.Buffer
	for _, record := range sets.Records {
		stream.Write(startCode)
		stream.Write(record)
	}
	for _, unit := range units {
		for _, nalu := range splitSample(t, unit.Payload) {
			stream.Write(startCode)
			stream.Write(nalu)
		}
	}
	return stream.Bytes()
}
