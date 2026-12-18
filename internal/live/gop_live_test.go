//go:build live

package live

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Concern: a keyframe interval that does not divide the segment duration is
// refused while its neighbour channel runs on (#1258 criterion 3).

// gopDocument is two single-encoder channels on one 2 s grid: "gop" is fed a 3 s
// keyframe interval and "steady" the suite's usual 2 s one, from one ffmpeg.
const gopDocument = `listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
node: timingInvariants: true
channels: {
	gop: {
		inputs: hi: {
			address: {transport: "udp", host: "127.0.0.1", port: @INPUT_HI_PORT@}
			tracks: [
				{name: "v1080", kind: "video", bandwidth: 1200000},
				{name: "a-main", kind: "audio", bandwidth: 128000, language: "en"},
			]
		}
		segmentDuration: "2s"
		chunkDuration:   "500ms"
		window:          "20s"
		startPolicy:     "strict"
	}
	steady: {
		inputs: hi: {
			address: {transport: "udp", host: "127.0.0.1", port: @INPUT_MID_PORT@}
			tracks: [
				{name: "v1080", kind: "video", bandwidth: 1200000},
				{name: "a-main", kind: "audio", bandwidth: 128000, language: "en"},
			]
		}
		segmentDuration: "2s"
		chunkDuration:   "500ms"
		window:          "20s"
		startPolicy:     "strict"
	}
}
`

// TestANonDividingGOPIsRefused is #1258's criterion 3: a real encoder at -g 75
// (3 s at 25 fps) into a 2 s grid fails its channel by name, and A14's series
// (open_origin_channel_lifecycle{lifecycle="failed"} == 1, deploy/alerts.yaml,
// runbook A14) reads 1 for it, while a channel beside it on the same node, fed a
// 2 s cadence by the same ffmpeg, goes LIVE and reads 0. That A14 fires on that
// series is promtool's (deploy/alerts_test.yaml, in make check); this lane is that
// the series is what a non-dividing GOP produces. The unit rows in
// internal/channel/gopoffgrid_test.go hold where the refusal lands and the
// scene-cut cases.
func TestANonDividingGOPIsRefused(t *testing.T) {
	t.Parallel()
	const (
		frameRate = 25
		refused   = 3 * frameRate // -g 75: 3 s
		accepted  = 2 * frameRate // -g 50: 2 s
	)
	h := newHarnessFromBody(t, "gop", []byte(gopDocument), feedChoice{coldStart: true})
	h.expectsLifecycleFailure("gop", "a 3 s GOP does not divide its 2 s grid, which is this lane's refusal")
	h.expectsPipelineEndDiscards("the gop channel's pipeline ends when it fails on its cadence")
	h.expectsCounterToMove("open_origin_units_unanchorable_total", "the gop channel's refusal counts once on v1080 "+
		"under reason=\"gop-off-grid\", read below beside A14's series (#1640)")
	// The same pipeline end cancels the stage, which counts what it still holds
	// on its own edge: 3 v1080 units in one run in seventeen (#1443). The
	// declaration is per edge, so steady's timing edge is no longer held at zero
	// after its first segment either.
	h.expectsDiscards("timing", "the gop channel's failure cancels its pipeline's stage with media "+
		"still held, which it counts (#658)")
	// Until the cadence is known, the positions a 3 s GOP gives no keyframe to
	// open on are lost: the packager drops their video, 100 units in each of six
	// runs (two of the three positions before the refusal at about 6 s). That is
	// the cost the refusal ends, so it is declared for this lane, and steady's own
	// packager edge is held at zero below, since a declaration is per edge and not
	// per channel.
	h.expectsDiscards("packager", "the gop channel's positions with no keyframe to open on, "+
		"until the cadence is known and the channel fails")

	encoder := h.videoEncoder()
	leg := func(frames, port int) []string {
		args := []string{"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
		args = append(args, withGOP(encoder, frames)...)
		return append(args, "-c:a", "aac", "-b:a", "96k", "-ac", "1", "-f", "mpegts",
			fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", port))
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=640x360:rate=%d", frameRate),
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000"}
	args = append(args, leg(refused, h.ports.Hi)...)
	args = append(args, leg(accepted, h.ports.Mid)...)
	args = append(args, "-progress", "pipe:1", "-nostats")
	h.feed = startProcess(t, "ffmpeg gop", "ffmpeg", args...)
	h.WaitFor(15*time.Second, "feed progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})

	// The refusal: a failed lifecycle whose reason is the stage's own words. On an
	// unbroken feed the stage locks the cadence on the third keyframe, 6 s past
	// the join; a break between keyframes restarts that count (observeGOP's torn).
	// This feed is unbroken, so the refusal comes at about 6 s. It came at 18 s
	// until #1431: two packets whose zero-length adaptation field the demuxer
	// read as a discontinuity each restarted the count. The minute
	// is a wait and not a bound on the product: the lane asserts that the refusal
	// comes and what it says, not when. If breaks kept the cadence unlocked past
	// maxGOPSteps (internal/timing/cadence.go) the check would go quiet, and this
	// wait is where that shows, red.
	var gop gopStream
	h.WaitFor(60*time.Second, "the gop channel failed", func() (bool, string, error) {
		streams, body, err := readGOPStreams(h)
		if err != nil {
			return false, body, err
		}
		gop = streams["gop"]
		return gop.Lifecycle == "failed", body, nil
	})
	const want = "GOP 3s does not divide segmentDuration 2s"
	if !strings.Contains(gop.Reason, want) {
		t.Errorf("the gop channel failed with reason %q, want it to name %q", gop.Reason, want)
	}

	// The control: the same ffmpeg's 2 s leg is LIVE beside it.
	waitForLiveChannel(t, h, "steady", "v1080", "a-main")
	streams, body, err := readGOPStreams(h)
	if err != nil {
		t.Fatalf("reading /api/streams: %v\n%s", err, body)
	}
	if steady := streams["steady"]; steady.Lifecycle != "running" {
		t.Errorf("the steady channel's lifecycle is %q (reason %q), want running: a 2s cadence divides d",
			steady.Lifecycle, steady.Reason)
	}

	// A14's series, per channel.
	for channel, wantFailed := range map[string]float64{"gop": 1, "steady": 0} {
		series := fmt.Sprintf(`open_origin_channel_lifecycle{channel=%q,lifecycle="failed"}`, channel)
		value, present, scraped, err := h.metric(series)
		if err != nil || !present {
			t.Fatalf("%s is not in the scrape (err %v):\n%s", series, err, scraped)
		}
		if value != wantFailed {
			t.Errorf("%s = %v, want %v", series, value, wantFailed)
		}
	}

	// The refusal's own count, beside A14's series (#1640): once on the refused
	// track, and on no other track or channel. Absent and 0 read the same here,
	// since each series is exported from a track's first count of its reason.
	// The declaration above is by family, so the sweep no longer holds off-map at
	// zero on this lane: it is held here, on both channels, instead.
	scraped, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	values := ParseMetrics(scraped)
	for _, channel := range []string{"gop", "steady"} {
		for _, track := range []string{"v1080", "a-main"} {
			for _, reason := range []string{"gop-off-grid", "off-map"} {
				series := fmt.Sprintf(`open_origin_units_unanchorable_total{channel=%q,reason=%q,track=%q}`,
					channel, reason, track)
				want := 0.0
				if channel == "gop" && track == "v1080" && reason == "gop-off-grid" {
					want = 1
				}
				if got := values[series]; got != want {
					t.Errorf("%s = %v, want %v:\n%s", series, got, want, scraped)
				}
			}
		}
	}

	// The packager declaration above is gop's; steady loses nothing there.
	for _, track := range []string{"v1080", "a-main"} {
		series := fmt.Sprintf(`open_origin_dropped_units_total{channel="steady",edge="packager",track=%q}`, track)
		value, present, scraped, err := h.metric(series)
		if err != nil || !present {
			t.Fatalf("%s is not in the scrape (err %v): every declared track's stage edge has a series:\n%s",
				series, err, scraped)
		}
		if value != 0 {
			t.Errorf("%s = %v, want 0: a 2s cadence leaves no position without a keyframe", series, value)
		}
	}
}

// gopStream is the part of /api/streams this lane reads.
type gopStream struct {
	ID        string `json:"id"`
	Lifecycle string `json:"lifecycle"`
	Reason    string `json:"reason"`
}

// readGOPStreams is /api/streams by channel.
func readGOPStreams(h *Harness) (map[string]gopStream, string, error) {
	body, status, err := h.get(h.control, h.controlBase+"/api/streams")
	if err != nil || status != 200 {
		return nil, string(body), fmt.Errorf("GET /api/streams: status=%d err=%v", status, err)
	}
	var envelope struct {
		Channels []gopStream `json:"channels"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, string(body), err
	}
	byID := map[string]gopStream{}
	for _, stream := range envelope.Channels {
		byID[stream.ID] = stream
	}
	return byID, string(body), nil
}

// minKeyint is x265's minimum keyframe interval inside its -x265-params value.
var minKeyint = regexp.MustCompile(`min-keyint=\d+`)

// withGOP is the harness's encoder arguments with the keyframe interval set to
// frames: -g, and the minimum interval the x264 and x265 arguments pin beside it
// so that the encoder holds the cadence rather than only capping it.
func withGOP(encoder []string, frames int) []string {
	out := slices.Clone(encoder)
	for i := 1; i < len(out); i++ {
		switch out[i-1] {
		case "-g", "-keyint_min":
			out[i] = strconv.Itoa(frames)
		case "-x265-params":
			out[i] = minKeyint.ReplaceAllString(out[i], fmt.Sprintf("min-keyint=%d", frames))
		}
	}
	return out
}
