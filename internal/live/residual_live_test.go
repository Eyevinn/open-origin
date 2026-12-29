//go:build live

package live

import (
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/packager"
)

// Concern: the PTS-residual histogram reads the input's injected arrival error
// (#1259 criteria 1 and 4), on a real tsfeed sender.

// residualDocument is one UDP input at 25 fps on 2 s segments, a GOP of 50.
const residualDocument = `listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
node: timingInvariants: true
channels: %s: {
	inputs: hi: {
		address: {transport: "udp", host: "127.0.0.1", port: @INPUT_HI_PORT@}
		tracks: [
			{name: "v1080", kind: "video", bandwidth: 1200000},
			{name: "a-main", kind: "audio", bandwidth: 128000, language: "en"},
		]
	}
	segmentDuration: "2s"
	chunkDuration:   "500ms"
	window:          "60s"
	startPolicy:     "strict"
	periodPolicy:    "interval"
}
`

// residualBuckets are open_origin_ingest_pts_residual_seconds's le values as the
// exposition writes them (epic #1254 decision 12).
var residualBuckets = []string{"0.0005", "0.001", "0.002", "0.005", "0.01", "0.02", "0.04", "+Inf"}

// encode25 writes a 25 fps, GOP 50 transport stream of d seconds, muxed at
// tsfeed's pacing rate.
func encode25(t *testing.T, file string, seconds int) {
	t.Helper()
	encode := []string{"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-t", strconv.Itoa(seconds), "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-b:v", "800k", "-maxrate", "800k", "-bufsize", "1600k",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "96k",
		// tsfeed paces at 1.5 Mbit/s (MUXRATE_BPS), so the mux must be that
		// rate or the file goes out faster than it plays.
		"-f", "mpegts", "-muxrate", "1500000", "-y", file}
	if out, err := exec.Command("ffmpeg", encode...).CombinedOutput(); err != nil {
		t.Fatalf("generating the 25 fps encode: %v\n%s", err, out)
	}
}

// TestTheResidualHistogramReadsTheInput is #1259's criteria 1 and 4 live: the
// residual histogram, the noise gauge and the shadow counter on a clean 25 fps
// feed and on tsfeed --jitter 1, each on its own channel.
//
// Clean, every v1080 frame sits on its slot: every residual in side="late"'s
// le="0.0005" bucket, none early, σ 0, nothing counted within the noise. On
// --jitter 1, every PES timestamp moved by -1, 0 or +1 ms (σ √(2/3) ms): the
// residual is the frame's jitter against the anchoring keyframe's, so the
// ±1 ms buckets fill and nothing lands past 2 ms, and σ reads within 10 % of
// √(2/3) ms. Both channels export the series for v1080 and none for a-main
// (decision 1 on #1259), and no output identity breaks on either.
func TestTheResidualHistogramReadsTheInput(t *testing.T) {
	t.Parallel()
	const (
		feedFor = 3 * time.Minute
		segment = 2 * time.Second
	)
	file := filepath.Join(t.TempDir(), "residual.ts")
	encode25(t, file, int((feedFor+3*segment)/time.Second))
	injected := math.Sqrt(2.0/3.0) * 1e-3

	for _, arm := range []struct {
		channel string
		jitter  bool
	}{{"clean", false}, {"jitter", true}} {
		t.Run(arm.channel, func(t *testing.T) {
			t.Parallel()
			h := newHarnessFromBody(t, "residual-"+arm.channel,
				[]byte(fmt.Sprintf(residualDocument, arm.channel)), feedChoice{coldStart: true})
			args := []string{filepath.Join("..", "..", "test", "tsfeed", "tsfeed.py"),
				"--file", file, "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
				"--plan", fmt.Sprintf("clean:%d", int((feedFor+segment)/time.Second))}
			if arm.jitter {
				// As the jitter lane declares (decision 36 on #1257): a judged
				// jump's new boundary can split an audio frame.
				h.expectsReanchors(arm.channel, 0, "judged jump", anyAmount, jitterReanchors+": 21 in the survey of #1674")
				h.expectsReanchorDiscards(boundedByEvents, "jitter lasting into the frame after a keyframe is "+
					"judged a jump (decision 11), and a judged jump's new boundary can split an audio frame the "+
					"replaced anchor carries, which fits neither Interval (decision 33)")
				args = append(args, "--jitter", "1")
			}
			h.feed = startProcess(t, "tsfeed "+arm.channel, "python3", args...)
			h.WaitFor(15*time.Second, "tsfeed sending", func() (bool, string, error) {
				log := processText(h.feed)
				return strings.Contains(log, "-> clean"), log, nil
			})
			waitForLiveChannel(t, h, arm.channel, "v1080", "a-main")
			// The read below follows tsfeed's done line; the old sleep read about 2 s before the 182 s plan ended.
			// The time.Minute is slack that only bounds a failure, not a measured bound.
			h.WaitFor(feedFor+segment+time.Minute, "tsfeed done", func() (bool, string, error) {
				log := processText(h.feed)
				return tsfeedDone.MatchString(log), log, nil
			})

			body, err := h.metrics()
			if err != nil {
				t.Fatalf("reading the metrics: %v\n%s", err, body)
			}
			metrics := ParseMetrics(body)
			bucket := func(side, le string) float64 {
				return metrics[`open_origin_ingest_pts_residual_seconds_bucket{channel="`+arm.channel+
					`",side="`+side+`",track="v1080",le="`+le+`"}`]
			}
			count := func(side string) (float64, bool) {
				v, ok := metrics[`open_origin_ingest_pts_residual_seconds_count{channel="`+arm.channel+
					`",side="`+side+`",track="v1080"}`]
				return v, ok
			}
			late, haveLate := count("late")
			early, haveEarly := count("early")
			if !haveLate || !haveEarly {
				t.Fatalf("no residual series for v1080 on both sides:\n%s", body)
			}
			if strings.Contains(string(body), `open_origin_ingest_pts_residual_seconds_count{channel="`+arm.channel+
				`",side="late",track="a-main"}`) {
				t.Error("a-main exports a residual; no source defines an audio lattice")
			}
			var row []string
			for _, side := range []string{"early", "late"} {
				for _, le := range residualBuckets {
					row = append(row, fmt.Sprintf("%s≤%s:%.0f", side, le, bucket(side, le)))
				}
			}
			sigma := metrics[`open_origin_ingest_frame_noise_seconds{channel="`+arm.channel+`",track="v1080"}`]
			within := metrics[`open_origin_ingest_jumps_within_noise_total{channel="`+arm.channel+`",track="v1080"}`]
			reanchors := reanchorsOf(metrics, arm.channel)
			t.Logf("%s: %.0f early, %.0f late; %s; σ %.4f ms; %.0f re-anchors, %.0f within the noise",
				arm.channel, early, late, strings.Join(row, " "), sigma*1e3, reanchors, within)

			if late+early < float64(feedFor/(40*time.Millisecond))/2 {
				t.Errorf("only %.0f residuals over %s of 25 fps", late+early, feedFor)
			}
			if arm.jitter {
				if bucket("early", "0.001") == 0 || bucket("late", "0.001") == 0 ||
					bucket("early", "0.0005") == bucket("early", "0.001") {
					t.Errorf("the ±1 ms buckets did not fill: %s", strings.Join(row, " "))
				}
				if bucket("early", "0.002") != early || bucket("late", "0.002") != late {
					t.Errorf("a residual past 2 ms on ±1 ms jitter: %s", strings.Join(row, " "))
				}
				if off := math.Abs(sigma-injected) / injected; off > 0.10 {
					t.Errorf("σ reads %.4f ms, %.0f %% off the injected %.4f ms", sigma*1e3, 100*off, injected*1e3)
				}
			} else {
				if early != 0 || bucket("late", "0.0005") != late {
					t.Errorf("a clean feed's residuals left the 0 bucket: %s", strings.Join(row, " "))
				}
				if sigma != 0 || within != 0 {
					t.Errorf("a clean feed reads σ %.4f ms and %.0f jumps within the noise, want 0 and 0", sigma*1e3, within)
				}
			}
			for _, track := range []string{"v1080", "a-main"} {
				for _, identity := range packager.Identities() {
					key := `open_origin_output_identity_violations_total{channel="` + arm.channel + `",identity="` +
						identity + `",track="` + track + `"}`
					if v, ok := metrics[key]; !ok || v != 0 {
						t.Errorf("%s = %v (exported %v), want 0", key, v, ok)
					}
				}
			}
		})
	}
}
